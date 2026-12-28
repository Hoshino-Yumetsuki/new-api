package helper

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"

	"github.com/gin-gonic/gin"
)

const (
	InitialScannerBufferSize    = 64 << 10  // 64KB (64*1024)
	DefaultMaxScannerBufferSize = 128 << 20 // 64MB (64*1024*1024) default SSE buffer size
	DefaultPingInterval         = 10 * time.Second
	streamWriteTimeout          = 30 * time.Second // bounds writes blocked by a client that stopped reading
	streamMinClientRate         = 8 << 10          // bytes per second
	// maxNonEventText bounds what is kept of upstream text sent outside SSE
	// events in a stream that carries none.
	maxNonEventText = 2 << 10
)

func getScannerBufferSize() int {
	if constant.StreamScannerMaxBufferMB > 0 {
		return constant.StreamScannerMaxBufferMB << 20
	}
	return DefaultMaxScannerBufferSize
}

// NewStreamScanner shares relay scanner configuration. Callers buffering bounded
// task state may additionally cap a line without increasing the configured limit.
func NewStreamScanner(reader io.Reader, maxBytes ...int) *bufio.Scanner {
	limit := getScannerBufferSize()
	if len(maxBytes) > 0 && maxBytes[0] > 0 {
		limit = min(limit, maxBytes[0])
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, min(InitialScannerBufferSize, limit)), limit)
	return scanner
}

// TrackGenerationStream supplies terminal tracking for adaptors that own
// their scanner (e.g. NDJSON). They mark protocol success/failure themselves.
// Do not synthesize SSE no-event errors here: these transports keep their
// original response and retry behavior even when the upstream ends early.
func TrackGenerationStream(c *gin.Context, info *relaycommon.RelayInfo, scanner *bufio.Scanner) func() {
	status := relaycommon.NewStreamStatus()
	status.RequireTerminal()
	info.StreamStatus = status
	return func() {
		if info.Generation.DownstreamStopped || c.Request != nil && c.Request.Context().Err() != nil {
			status.SetEndReason(relaycommon.StreamEndReasonClientGone, nil)
		} else if err := scanner.Err(); err != nil {
			status.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
		} else {
			status.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
		}
	}
}

func copyCodexSSEHeaders(c *gin.Context, resp *http.Response) {
	if c == nil || c.Writer == nil || resp == nil {
		return
	}
	// codex
	for _, name := range []string{"X-Reasoning-Included", "X-Codex-Turn-State"} {
		values := resp.Header.Values(name)
		if !service.ShouldCopyUpstreamHeader(c, name, values) {
			continue
		}
		for _, value := range values {
			if value != "" {
				c.Writer.Header().Add(name, value)
			}
		}
	}
}

// streamActivityReader tracks upstream body progress even when a read has not
// completed an SSE line yet.
type streamActivityReader struct {
	io.Reader
	start    time.Time
	lastRead *atomic.Int64
}

func (r streamActivityReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.lastRead.Store(int64(time.Since(r.start)))
	}
	return n, err
}

// StreamWriteBudget gives the writes of one stream a deadline of
// streamWriteTimeout past the time a client reading at streamMinClientRate
// needs for everything written so far. A fixed deadline per write cut slow
// clients off in the middle of a multi-megabyte image event, and the timeout
// looked like a client disconnect. The budget carries over between writes
// because the kernel can still hold megabytes of earlier writes and wakes a
// blocked writer only after a large part of them drains. A client that stops
// reading is still cut off once the budget runs out. Callers serialize writes.
type StreamWriteBudget struct {
	drainBy time.Time
}

// Deadline returns the write deadline for n more bytes written at now.
func (b *StreamWriteBudget) Deadline(now time.Time, n int) time.Time {
	if b.drainBy.Before(now) {
		b.drainBy = now
	}
	b.drainBy = b.drainBy.Add(time.Duration(n) * time.Second / streamMinClientRate)
	return b.drainBy.Add(streamWriteTimeout)
}

// streamResponseWriter sets the connection write deadline from its budget
// before every write and clears it after a flush. Writers that don't support
// deadlines (e.g. httptest recorders) are silently ignored.
type streamResponseWriter struct {
	gin.ResponseWriter
	budget    StreamWriteBudget
	flushMu   sync.Mutex
	flushErr  error
	flushDone bool
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(p)))
	return w.ResponseWriter.Write(p)
}

func (w *streamResponseWriter) WriteString(s string) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(s)))
	return w.ResponseWriter.WriteString(s)
}

func (w *streamResponseWriter) Flush() {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	w.flushErr = w.flush()
	w.flushDone = true
}

func (w *streamResponseWriter) FlushError() error {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	w.flushErr = w.flush()
	w.flushDone = true
	return w.flushErr
}

func (w *streamResponseWriter) LastFlushError() error {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	if !w.flushDone {
		return nil
	}
	w.flushDone = false
	return w.flushErr
}

func (w *streamResponseWriter) flush() error {
	controller := http.NewResponseController(w.ResponseWriter)
	defer controller.SetWriteDeadline(time.Time{})

	// Gin's writer discards FlushError from the HTTP/2 writer it wraps. Find
	// the nearest error-aware writer first, then flush through it only once.
	var writer http.ResponseWriter = w.ResponseWriter
	for writer != nil {
		if flusher, ok := writer.(interface{ FlushError() error }); ok {
			w.ResponseWriter.WriteHeaderNow()
			return flusher.FlushError()
		}
		unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		writer = unwrapper.Unwrap()
	}
	w.ResponseWriter.Flush()
	return nil
}

// Unwrap lets http.ResponseController reach the connection.
func (w *streamResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// StreamScannerOption customizes StreamScannerHandler behavior.
type StreamScannerOption func(*streamScannerConfig)

type streamScannerConfig struct {
	isFirstResponse func(data string) bool
}

// WithFirstResponsePredicate delays info.SetFirstResponseTime until a
// non-[DONE] SSE data frame satisfies pred. A nil predicate preserves the
// default behavior of recording the first non-[DONE] data frame.
func WithFirstResponsePredicate(pred func(data string) bool) StreamScannerOption {
	return func(cfg *streamScannerConfig) {
		cfg.isFirstResponse = pred
	}
}

func StreamScannerHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, dataHandler func(data string, sr *StreamResult), opts ...StreamScannerOption) {

	if resp == nil || dataHandler == nil {
		return
	}

	var cfg streamScannerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Finish the request keepalive before changing headers. The scanner owns
	// subsequent ping and data writes through its shared write mutex.
	if writer := keepAliveWriter(c); writer != nil {
		writer.stop()
	}

	// 无条件新建 StreamStatus
	info.StreamStatus = relaycommon.NewStreamStatus()
	// Text the upstream sends outside SSE events before its first event, such
	// as a JSON error body returned with status 200, explains a stream that
	// never produces one. Only the scanner goroutine writes it, and it is read
	// after that goroutine has exited.
	receivedBefore := info.ReceivedResponseCount
	var nonEventText strings.Builder

	ctx, cancel := context.WithCancel(context.Background())

	streamingTimeout := time.Duration(constant.StreamingTimeout) * time.Second

	// Use elapsed monotonic time so clock adjustments cannot expire a live stream.
	start := time.Now()
	var upstreamLastRead atomic.Int64
	var (
		stopChan    = make(chan bool, 3) // 增加缓冲区避免阻塞
		scanner     = NewStreamScanner(streamActivityReader{Reader: resp.Body, start: start, lastRead: &upstreamLastRead})
		timer       = time.NewTimer(streamingTimeout)
		pingTicker  *time.Ticker
		writeMutex  sync.Mutex     // Mutex to protect concurrent writes
		wg          sync.WaitGroup // 用于等待所有 goroutine 退出
		cleanupOnce sync.Once
		stopOnce    sync.Once
	)

	stop := func() {
		stopOnce.Do(func() {
			close(stopChan)
		})
	}

	generalSettings := operation_setting.GetGeneralSetting()
	pingEnabled := generalSettings.PingIntervalEnabled && !info.DisablePing
	pingInterval := time.Duration(generalSettings.PingIntervalSeconds) * time.Second
	if pingInterval <= 0 {
		pingInterval = DefaultPingInterval
	}

	if pingEnabled {
		pingTicker = time.NewTicker(pingInterval)
	}

	logger.LogDebug(c, "relay timeout seconds: %d", common.RelayTimeout)
	logger.LogDebug(c, "relay max idle conns: %d", common.RelayMaxIdleConns)
	logger.LogDebug(c, "relay max idle conns per host: %d", common.RelayMaxIdleConnsPerHost)
	logger.LogDebug(c, "streaming timeout seconds: %d", int64(streamingTimeout.Seconds()))
	logger.LogDebug(c, "ping interval seconds: %d", int64(pingInterval.Seconds()))

	cleanup := func() {
		cleanupOnce.Do(func() {
			cancel()
			stop()
			if resp.Body != nil {
				_ = resp.Body.Close()
			}

			timer.Stop()
			if pingTicker != nil {
				pingTicker.Stop()
			}

			wg.Wait()
		})
	}
	// Ensure gin.Context is not returned to Gin's pool while any stream goroutine can still use it.
	defer cleanup()

	scanner.Split(bufio.ScanLines)
	copyCodexSSEHeaders(c, resp)
	SetEventStreamHeaders(c)

	ctx = context.WithValue(ctx, "stop_chan", stopChan)

	// Handle ping data sending with improved error handling
	if pingEnabled && pingTicker != nil {
		wg.Add(1)
		gopool.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogError(c, common.LogText("ping goroutine panic: %v", r))
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("ping panic: %v", r))
					stop()
				}
				logger.LogDebug(c, "ping goroutine exited")
				wg.Done()
			}()

			// 添加超时保护，防止 goroutine 无限运行
			maxPingDuration := 30 * time.Minute // 最大 ping 持续时间
			pingTimeout := time.NewTimer(maxPingDuration)
			defer pingTimeout.Stop()

			for {
				select {
				case <-pingTicker.C:
					var err error
					func() {
						writeMutex.Lock()
						defer writeMutex.Unlock()
						err = PingData(c)
					}()
					if err != nil {
						logger.LogError(c, common.LogText("ping data error: %s", err.Error()))
						info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPingFail, err)
						stop()
						return
					}
					logger.LogDebug(c, "ping data sent")
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				case <-c.Request.Context().Done():
					return
				case <-pingTimeout.C:
					logger.LogError(c, common.LogText("ping goroutine max duration reached"))
					return
				}
			}
		})
	}

	dataChan := make(chan string, 10)
	sr := newStreamResult(info.StreamStatus)

	wg.Add(1)
	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogError(c, common.LogText("data handler goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("handler panic: %v", r))
			}
			stop()
			wg.Done()
		}()
		for data := range dataChan {
			sr.reset()
			func() {
				writeMutex.Lock()
				defer writeMutex.Unlock()
				dataHandler(data, sr)
			}()
			if sr.IsStopped() {
				return
			}
		}
	})

	// Scanner goroutine with improved error handling
	wg.Add(1)
	common.RelayCtxGo(ctx, func() {
		defer func() {
			close(dataChan)
			if r := recover(); r != nil {
				logger.LogError(c, common.LogText("scanner goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("scanner panic: %v", r))
			}
			stop()
			logger.LogDebug(c, "scanner goroutine exited")
			wg.Done()
		}()

		for scanner.Scan() {
			// 检查是否需要停止
			select {
			case <-stopChan:
				return
			case <-ctx.Done():
				return
			default:
			}

			data := scanner.Text()
			logger.LogDebug(c, "stream scanner data: %s", data)

			// Some upstreams omit the newline between event: and data:.
			// Recover only event-prefixed lines; never rewrite payload contents.
			if strings.HasPrefix(data, "event:") {
				if dataStart := strings.Index(data, "data:"); dataStart > len("event:") {
					data = data[dataStart:]
				}
			}

			data, hasDataPrefix := strings.CutPrefix(data, "data:")
			data = strings.TrimSpace(data)
			if !hasDataPrefix && data != "[DONE]" {
				field, _, _ := strings.Cut(data, ":")
				sseField := field == "" || field == "event" || field == "id" || field == "retry"
				if info.ReceivedResponseCount == receivedBefore && !sseField && nonEventText.Len() < maxNonEventText {
					if nonEventText.Len() > 0 {
						nonEventText.WriteByte('\n')
					}
					nonEventText.WriteString(data[:min(len(data), maxNonEventText-nonEventText.Len())])
				}
				continue
			}
			if data == "" {
				continue
			}
			if data != "[DONE]" {
				if info.IsFirstResponsePending() && (cfg.isFirstResponse == nil || cfg.isFirstResponse(data)) {
					info.SetFirstResponseTime()
				}
				info.ReceivedResponseCount++

				select {
				case dataChan <- data:
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				}
			} else {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
				logger.LogDebug(c, "received [DONE], stopping scanner")
				return
			}
		}

		// Closing the upstream body is part of stopping the scanner. Its EOF or
		// read error must not replace the actual stop reason or add a false error.
		if ctx.Err() != nil {
			return
		}
		if err := scanner.Err(); err != nil {
			if err != io.EOF {
				logger.LogError(c, common.LogText("scanner error: %s", err.Error()))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
			}
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	})

	// The timeout measures upstream byte inactivity, including partial SSE lines.
streamLoop:
	for {
		select {
		case <-timer.C:
			idle := time.Since(start) - time.Duration(upstreamLastRead.Load())
			if remaining := streamingTimeout - idle; remaining > 0 {
				timer.Reset(remaining)
				continue
			}
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, nil)
			break streamLoop
		case <-stopChan:
			// EndReason already set by the goroutine that triggered stopChan.
			break streamLoop
		case <-c.Request.Context().Done():
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, c.Request.Context().Err())
			break streamLoop
		}
	}

	cleanup()
	if info.ReceivedResponseCount == receivedBefore {
		info.StreamStatus.MarkNoEvent(strings.ToValidUTF8(nonEventText.String(), ""), c.Writer.Size())
	}
	// All stream goroutines have joined. Done from a successfully delivered
	// protocol completion can now correct a cancellation that won while its
	// callback was still running. Bare EOF and failed writes never qualify.
	if sr.done && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone &&
		errors.Is(info.StreamStatus.EndError, context.Canceled) && !info.StreamStatus.HasErrors() {
		info.StreamStatus.EndReason = relaycommon.StreamEndReasonDone
		info.StreamStatus.EndError = nil
	}
	if info.StreamStatus.IsNormalEnd() && !info.StreamStatus.HasErrors() {
		logger.LogInfo(c, common.LogText("stream ended: %s", info.StreamStatus.Summary()))
	} else {
		logger.LogError(c, common.LogText("stream ended: %s, received=%d", info.StreamStatus.Summary(), info.ReceivedResponseCount))
	}
}
