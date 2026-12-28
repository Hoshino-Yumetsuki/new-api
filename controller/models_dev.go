package controller

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"golang.org/x/sync/singleflight"
)

const (
	modelsDevURL             = "https://models.dev/experimental/v2.0/api.json?include=openai-codex"
	modelsDevRefreshInterval = time.Hour
	modelsDevRetryInterval   = 5 * time.Minute
)

type modelsDevReasoning struct {
	Supported bool     `json:"supported"`
	Effort    []string `json:"effort"`
}

type modelsDevFeatures struct {
	Reasoning *modelsDevReasoning `json:"reasoning"`
	Tools     struct {
		Supported bool `json:"supported"`
	} `json:"tools"`
}

// Only capability metadata is imported, never catalog prices.
type modelsDevCapabilities struct {
	ID               string             `json:"id"`
	CanonicalModelID string             `json:"canonical_id"`
	Name             string             `json:"name"`
	Description      string             `json:"description"`
	Capabilities     *modelsDevFeatures `json:"capabilities"`
	API              struct {
		Responses struct {
			Capabilities modelsDevFeatures `json:"capabilities"`
		} `json:"responses"`
	} `json:"api"`
	Modalities struct {
		Input []string `json:"input"`
	} `json:"modalities"`
	Limit struct {
		Context int64 `json:"context"`
		Input   int64 `json:"input"`
	} `json:"limit"`
	native bool
}

type modelsDevCapabilityCache struct {
	sync.RWMutex
	models map[string]*modelsDevCapabilities
	etag   string
	timer  *time.Timer
	fetch  singleflight.Group
}

var modelsDevCatalog = &modelsDevCapabilityCache{}

// Only the cold load blocks readers. Published catalogs are immutable.
func getModelsDevCapabilities(ctx context.Context) (map[string]*modelsDevCapabilities, error) {
	cache := modelsDevCatalog
	cache.RLock()
	models := cache.models
	cache.RUnlock()
	if models != nil {
		return models, nil
	}

	result, err, _ := cache.fetch.Do("catalog", func() (any, error) {
		cache.RLock()
		models := cache.models
		cache.RUnlock()
		if models != nil {
			return models, nil
		}
		return cache.refresh(ctx)
	})
	if err != nil {
		return nil, err
	}
	return result.(map[string]*modelsDevCapabilities), nil
}

// After the first successful load, each refresh schedules the next one only
// after it finishes. The timer never depends on a client request's lifetime.
func (cache *modelsDevCapabilityCache) refresh(ctx context.Context) (map[string]*modelsDevCapabilities, error) {
	cache.RLock()
	etag, cold := cache.etag, cache.models == nil
	cache.RUnlock()
	models, etag, err := fetchModelsDevCapabilities(ctx, etag)
	next := modelsDevRefreshInterval
	if err != nil {
		if cold {
			return nil, err
		}
		common.SysError(common.LogText("Failed to refresh models.dev capabilities: %v", err))
		next = modelsDevRetryInterval
	}
	cache.Lock()
	defer cache.Unlock()
	if models != nil {
		cache.models, cache.etag = models, etag
	}
	if cache.timer == nil {
		cache.timer = time.AfterFunc(next, func() { cache.refresh(context.Background()) })
	} else {
		cache.timer.Reset(next)
	}
	return cache.models, nil
}

func fetchModelsDevCapabilities(ctx context.Context, etag string) (map[string]*modelsDevCapabilities, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsDevURL, nil)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := getHTTPClient().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && etag != "" {
		return nil, etag, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("models.dev returned HTTP %d", resp.StatusCode)
	}

	var providers map[string]struct {
		Models map[string]*modelsDevCapabilities `json:"models"`
	}
	if err := common.DecodeJsonBody(io.LimitReader(resp.Body, 32<<20), &providers); err != nil {
		return nil, "", fmt.Errorf("decode models.dev capabilities: %w", err)
	}
	models := make(map[string]*modelsDevCapabilities)
	// Stable ordering resolves duplicate third-party offerings consistently;
	// a model's native offering takes precedence over reseller metadata.
	for _, providerID := range slices.Sorted(maps.Keys(providers)) {
		provider := providers[providerID]
		for _, modelID := range slices.Sorted(maps.Keys(provider.Models)) {
			entry := provider.Models[modelID]
			if entry == nil || entry.Capabilities == nil {
				return nil, "", fmt.Errorf("missing models.dev capabilities for %s/%s", providerID, modelID)
			}
			// Codex expects each modality once, not one entry per MIME type.
			input := entry.Modalities.Input[:0]
			for _, mime := range entry.Modalities.Input {
				modality, _, _ := strings.Cut(mime, "/")
				switch modality {
				case "text", "image", "audio":
					if !slices.Contains(input, modality) {
						input = append(input, modality)
					}
				}
			}
			entry.Modalities.Input = input
			entry.native = entry.CanonicalModelID == "" || strings.HasPrefix(entry.CanonicalModelID, providerID+"/")
			_, canonicalSlug, _ := strings.Cut(entry.CanonicalModelID, "/")
			for _, key := range [...]string{modelID, entry.ID, entry.CanonicalModelID, canonicalSlug} {
				if key == "" {
					continue
				}
				current, exists := models[key]
				if !exists || entry.native && !current.native {
					models[key] = entry
				}
			}
			models[providerID+"/"+modelID] = entry
			// The v2 feed consolidated provider names and regional Bedrock IDs.
			// Keep matching gateway slugs published by the previous catalog.
			switch providerID {
			case "azure":
				models["azure-cognitive-services/"+modelID] = entry
			case "google-vertex":
				if strings.HasPrefix(entry.CanonicalModelID, "anthropic/") {
					models["google-vertex-anthropic/"+modelID] = entry
				}
			case "amazon-bedrock":
				if base, ok := strings.CutPrefix(modelID, "us."); ok && provider.Models[base] == nil {
					models[base] = entry
					models["amazon-bedrock/"+base] = entry
				}
			}
		}
	}
	if len(models) == 0 {
		return nil, "", fmt.Errorf("models.dev returned no model capabilities")
	}
	return models, resp.Header.Get("ETag"), nil
}
