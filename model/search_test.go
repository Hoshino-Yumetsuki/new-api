package model

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Literal table joins require a dedicated database or schema for each run.
func useSearchMatrixDB(t *testing.T, dialect string) *gorm.DB {
	t.Helper()
	var driver gorm.Dialector
	switch dialect {
	case "sqlite":
		driver = sqlite.Open(":memory:")
	case "mysql":
		dsn := os.Getenv("TEST_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_MYSQL_DSN is not configured")
		}
		driver = mysql.Open(dsn)
	case "postgres":
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN is not configured")
		}
		driver = postgres.Open(dsn)
	default:
		t.Fatalf("unsupported database %q", dialect)
	}
	db, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	if dialect != "sqlite" {
		name := fmt.Sprintf("search_verify_%d", time.Now().UnixNano())
		if dialect == "mysql" {
			require.NoError(t, db.Exec("CREATE DATABASE `"+name+"`").Error)
			t.Cleanup(func() { assert.NoError(t, db.Exec("DROP DATABASE `"+name+"`").Error) })
			require.NoError(t, db.Exec("USE `"+name+"`").Error)
		} else {
			require.NoError(t, db.Exec("CREATE SCHEMA \""+name+"\"").Error)
			t.Cleanup(func() { assert.NoError(t, db.Exec("DROP SCHEMA \""+name+"\" CASCADE").Error) })
			require.NoError(t, db.Exec("SET search_path TO \""+name+"\"").Error)
		}
	}
	tables := []any{&User{}, &Token{}, &Channel{}, &Model{}, &Vendor{}, &Redemption{}, &TopUp{}}
	require.NoError(t, db.AutoMigrate(tables...))
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
	})
	versionQuery := "SELECT version()"
	if dialect == "sqlite" {
		versionQuery = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
	t.Logf("database version: %s", version)
	return db
}

func TestConsoleSearchDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := useSearchMatrixDB(t, dialect)
			users := []User{
				{Id: 101, Username: "Alpha_Unit", Password: "unused", Group: "vip", AffCode: "u1"},
				{Id: 102, Username: "AlphaXUnit", Password: "unused", Group: "vip", AffCode: "u2"},
				{Id: 103, Username: "Percent%Team", Password: "unused", Group: "basic", AffCode: "u3"},
				{Id: 104, Username: "PercentXTeam", Password: "unused", Group: "basic", AffCode: "u4"},
				{Id: 105, Username: "Élodie", Password: "unused", Group: "basic", AffCode: "u5"},
			}
			require.NoError(t, db.Create(&users).Error)
			for _, tc := range []struct {
				name, keyword, group string
				want                 []int
			}{
				{"mixed case infix", "pHa", "vip", []int{101, 102}},
				{"literal underscore", "a_u", "vip", []int{101}},
				{"literal percent", "t%t", "basic", []int{103}},
				{"unicode lowercase", "élo", "basic", []int{105}},
				{"numeric id", "101", "vip", []int{101}},
				{"numeric id group isolation", "101", "basic", nil},
			} {
				t.Run("users/"+tc.name, func(t *testing.T) {
					rows, total, err := SearchUsers(tc.keyword, tc.group, nil, nil, 0, 20)
					require.NoError(t, err)
					var ids []int
					for _, row := range rows {
						ids = append(ids, row.Id)
					}
					assert.ElementsMatch(t, tc.want, ids)
					assert.EqualValues(t, len(tc.want), total)
				})
			}

			t.Run("dashboard username filter", func(t *testing.T) {
				require.NoError(t, db.AutoMigrate(&QuotaData{}))
				require.NoError(t, db.Create(&[]QuotaData{
					{UserID: 101, Username: "Alpha_Unit", UseGroup: "vip", CreatedAt: 1000, Quota: 11},
					{UserID: 102, Username: "AlphaXUnit", UseGroup: "vip", CreatedAt: 1000, Quota: 23},
				}).Error)
				rows, err := GetAllQuotaDates(900, 1100, "HA_u")
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 101, rows[0].UserID)
				for _, role := range []int{common.RoleAdminUser, common.RoleRootUser} {
					rows, err := GetFlowQuotaData(900, 1100, "HA_u", 0, role)
					require.NoError(t, err)
					require.Len(t, rows, 1)
					assert.Equal(t, 101, rows[0].UserID)
				}
				self, err := GetFlowQuotaData(900, 1100, "HA_u", 102, common.RoleCommonUser)
				require.NoError(t, err)
				require.Len(t, self, 1)
				assert.Equal(t, 23, self[0].Quota)
			})

			setting := operation_setting.GetTokenSetting()
			oldMax := setting.MaxUserTokens
			setting.MaxUserTokens = 100
			t.Cleanup(func() { setting.MaxUserTokens = oldMax })
			tokens := []Token{
				{Id: 201, UserId: 101, Name: "Alpha_Token", Key: "AbCdHiddenMiddleWXYZ"},
				{Id: 202, UserId: 101, Name: "AlphaXToken", Key: "QrstDifferentTail"},
				{Id: 203, UserId: 102, Name: "Alpha_Token", Key: "AbCdOtherMiddleWXYZ"},
				{Id: 204, UserId: 101, Name: "ShortKey", Key: "J9q"},
				{Id: 205, UserId: 101, Name: "MediumKey", Key: "Lm4ab6Qz"},
			}
			require.NoError(t, db.Create(&tokens).Error)
			for _, tc := range []struct {
				name, keyword, key string
				owner              int
				want               []int
			}{
				{"name infix owner scoped", "pHa", "", 101, []int{201, 202}},
				{"literal underscore", "a_t", "", 101, []int{201}},
				{"explicit percent pattern", "Al%Token", "", 101, []int{201, 202}},
				{"visible key prefix", "", "aBcD", 101, []int{201}},
				{"visible key suffix", "", "wXyZ", 101, []int{201}},
				{"prefix with SK marker", "", "SK-aBcD", 101, []int{201}},
				{"full key", "", "SK-AbCdHiddenMiddleWXYZ", 101, []int{201}},
				{"hidden middle is not searchable", "", "HiddenMiddle", 101, nil},
				{"key owner scoped", "", "AbCdOtherMiddleWXYZ", 101, nil},
				{"short key concealed", "", "J9", 101, nil},
				{"short full key", "", "J9q", 101, []int{204}},
				{"medium visible prefix", "", "Lm", 101, []int{205}},
				{"medium hidden middle", "", "4ab6", 101, nil},
			} {
				t.Run("tokens/"+tc.name, func(t *testing.T) {
					rows, total, err := SearchUserTokens(tc.owner, tc.keyword, tc.key, 0, 20)
					require.NoError(t, err)
					var ids []int
					for _, row := range rows {
						ids = append(ids, row.Id)
					}
					assert.ElementsMatch(t, tc.want, ids)
					assert.EqualValues(t, len(tc.want), total)
				})
			}
			t.Run("tokens/over limit exact name fallback", func(t *testing.T) {
				setting.MaxUserTokens = 1
				defer func() { setting.MaxUserTokens = 100 }()
				rows, total, err := SearchUserTokens(101, "Alpha_Token", "", 0, 20)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 201, rows[0].Id)
				assert.EqualValues(t, 1, total)
				rows, total, err = SearchUserTokens(101, "pha", "", 0, 20)
				require.NoError(t, err)
				assert.Empty(t, rows)
				assert.Zero(t, total)
			})

			tag := "provider-tag"
			channels := []Channel{
				{Id: 301, Name: "Azure_Channel", Key: "channel-secret-one", Models: "FancyModel", Group: "vip", Tag: &tag},
				{Id: 302, Name: "AzureXChannel", Key: "channel-secret-two", Models: "FancyModel", Group: "vip"},
			}
			require.NoError(t, db.Create(&channels).Error)
			t.Run("channels and tags", func(t *testing.T) {
				query := ApplyChannelGroupFilter(db.Model(&Channel{}), "vip").Session(&gorm.Session{})
				var rows []*Channel
				require.NoError(t, ApplyChannelSearchFilter(query, "uRe_c", "cYmO", false).Omit("key").Find(&rows).Error)
				require.Len(t, rows, 1)
				assert.Equal(t, 301, rows[0].Id)
				assert.Empty(t, rows[0].Key)
				tags, err := GetPaginatedChannelTags(ApplyChannelSearchFilter(query, "uRe_c", "cYmO", true), 0, 10)
				require.NoError(t, err)
				require.Len(t, tags, 1)
				assert.Equal(t, tag, *tags[0])
			})

			vendors := []Vendor{{Id: 401, Name: "Provider_Cloud"}, {Id: 402, Name: "ProviderXCloud"}}
			models := []Model{{Id: 501, ModelName: "Ultra_Model", VendorID: 401}, {Id: 502, ModelName: "UltraXModel", VendorID: 402}}
			require.NoError(t, db.Create(&vendors).Error)
			require.NoError(t, db.Create(&models).Error)
			t.Run("models and vendors", func(t *testing.T) {
				foundModels, total, err := SearchModels("Ra_m", "", "", "", 0, 20)
				require.NoError(t, err)
				require.Len(t, foundModels, 1)
				assert.Equal(t, 501, foundModels[0].Id)
				assert.EqualValues(t, 1, total)
				foundModels, total, err = SearchModels("", "Er_c", "", "", 0, 20)
				require.NoError(t, err)
				require.Len(t, foundModels, 1)
				assert.Equal(t, 501, foundModels[0].Id)
				assert.EqualValues(t, 1, total)
				foundVendors, total, err := SearchVendors("Er_c", 0, 20)
				require.NoError(t, err)
				require.Len(t, foundVendors, 1)
				assert.Equal(t, 401, foundVendors[0].Id)
				assert.EqualValues(t, 1, total)
			})

			redemptions := []Redemption{{Id: 601, Name: "Special_Code", Key: "redemption-one"}, {Id: 602, Name: "SpecialXCode", Key: "redemption-two"}}
			require.NoError(t, db.Create(&redemptions).Error)
			t.Run("redemptions", func(t *testing.T) {
				rows, total, err := SearchRedemptions("IaL_c", "", 0, 20)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 601, rows[0].Id)
				assert.EqualValues(t, 1, total)
			})

			topups := []TopUp{
				{Id: 701, UserId: 101, TradeNo: "Invoice_Alpha", CreateTime: common.GetTimestamp()},
				{Id: 702, UserId: 101, TradeNo: "InvoiceXAlpha", CreateTime: common.GetTimestamp()},
				{Id: 703, UserId: 102, TradeNo: "Invoice_Beta", CreateTime: common.GetTimestamp()},
			}
			require.NoError(t, db.Create(&topups).Error)
			t.Run("topup trade search", func(t *testing.T) {
				page := &common.PageInfo{Page: 1, PageSize: 20}
				rows, total, err := SearchUserTopUps(101, "Ce_a", page)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 701, rows[0].Id)
				assert.EqualValues(t, 1, total)
				rows, total, err = SearchAllTopUps("Ce_b", page)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 703, rows[0].Id)
				assert.EqualValues(t, 1, total)
			})
		})
	}
}
