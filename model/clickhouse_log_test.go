package model

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsClickHouseDSN(t *testing.T) {
	cases := []struct {
		dsn  string
		want bool
	}{
		{"clickhouse://default:pass@localhost:9000/logs", true},
		{"tcp://localhost:9000/logs", true},
		{"http://localhost:8123/logs", true},
		{"https://localhost:8443/logs", true},
		{"postgres://root:pass@localhost:5432/db", false},
		{"postgresql://root:pass@localhost:5432/db", false},
		{"root:pass@tcp(localhost:3306)/db", false},
		{"local", false},
		{"", false},
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, isClickHouseDSN(c.dsn), "dsn=%q", c.dsn)
	}
}

func TestNormalizeClickHouseDSN(t *testing.T) {
	// https without secure gets secure=true appended
	normalized := normalizeClickHouseDSN("https://default:pass@localhost:8443/logs")
	assert.Contains(t, normalized, "secure=true")
	assert.True(t, strings.HasPrefix(normalized, "https://"))

	// https that already specifies secure is left untouched
	assert.Equal(t,
		"https://localhost:8443/logs?secure=false",
		normalizeClickHouseDSN("https://localhost:8443/logs?secure=false"),
	)

	// non-https schemes are returned verbatim
	assert.Equal(t, "clickhouse://localhost:9000/logs", normalizeClickHouseDSN("clickhouse://localhost:9000/logs"))
	assert.Equal(t, "tcp://localhost:9000/logs", normalizeClickHouseDSN("tcp://localhost:9000/logs"))
}

func TestChooseDBRejectsClickHouseForMainDatabase(t *testing.T) {
	original, had := os.LookupEnv("SQL_DSN")
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv("SQL_DSN", original))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
	require.NoError(t, os.Setenv("SQL_DSN", "clickhouse://default:pass@localhost:9000/logs"))

	db, dbType, err := chooseDB("SQL_DSN", false)
	require.Error(t, err)
	assert.Nil(t, db)
	assert.Equal(t, common.DatabaseType(""), dbType)
	assert.Contains(t, err.Error(), "does not support ClickHouse")
}

func TestClickHouseLogTTLExpression(t *testing.T) {
	assert.Equal(t, "", clickHouseLogTTLExpression(0))
	assert.Equal(t, "", clickHouseLogTTLExpression(-5))
	assert.Equal(t, "toDateTime(created_at) + INTERVAL 30 DAY DELETE", clickHouseLogTTLExpression(30))
}

func TestClickHouseLogTTLClause(t *testing.T) {
	assert.Equal(t, "", clickHouseLogTTLClause(0))
	assert.Equal(t, "\nTTL toDateTime(created_at) + INTERVAL 7 DAY DELETE", clickHouseLogTTLClause(7))
}

func TestClickHouseLogCreateTableSQL(t *testing.T) {
	withoutTTL := clickHouseLogCreateTableSQL(0)
	assert.Contains(t, withoutTTL, "CREATE TABLE IF NOT EXISTS logs")
	assert.Contains(t, withoutTTL, "ENGINE = MergeTree()")
	assert.Contains(t, withoutTTL, "PARTITION BY toYYYYMM(toDateTime(created_at))")
	assert.Contains(t, withoutTTL, "ORDER BY (created_at, request_id)")
	assert.NotContains(t, withoutTTL, "TTL ")

	withTTL := clickHouseLogCreateTableSQL(30)
	assert.Contains(t, withTTL, "ORDER BY (created_at, request_id)")
	assert.Contains(t, withTTL, "TTL toDateTime(created_at) + INTERVAL 30 DAY DELETE")
}

func TestClickHouseCreateTableHasTTL(t *testing.T) {
	assert.True(t, clickHouseCreateTableHasTTL("CREATE TABLE logs (...)\nTTL toDateTime(created_at) + INTERVAL 30 DAY DELETE"))
	assert.True(t, clickHouseCreateTableHasTTL("CREATE TABLE logs (...) TTL toDateTime(created_at)"))
	assert.False(t, clickHouseCreateTableHasTTL("CREATE TABLE logs (...)\nORDER BY (created_at, request_id)"))
}

func TestClickHouseLogOrder(t *testing.T) {
	assert.Equal(t, "created_at desc, request_id desc", clickHouseLogOrder(""))
	assert.Equal(t, "logs.created_at desc, logs.request_id desc", clickHouseLogOrder("logs."))
}

func TestBuildLogLikeConditionUsesStandardEscape(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() {
		common.SetLogDatabaseType(originalLogDatabaseType)
	})
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)

	condition, pattern, err := buildLogLikeCondition("logs.model_name", "gpt_4%")

	require.NoError(t, err)
	assert.Equal(t, "search_lower(logs.model_name) LIKE search_lower(?) ESCAPE '!'", condition)
	assert.Equal(t, "gpt!_4%", pattern)
}

func TestBuildLogLikeConditionUsesClickHouseEscaping(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() {
		common.SetLogDatabaseType(originalLogDatabaseType)
	})
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)

	condition, pattern, err := buildLogLikeCondition("logs.model_name", `gpt_4\mini%`)

	require.NoError(t, err)
	assert.Equal(t, "lowerUTF8(logs.model_name) LIKE lowerUTF8(?)", condition)
	assert.Equal(t, `gpt\_4\\mini%`, pattern)
}

func TestLogAndTaskTextSearchDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := useSearchMatrixDB(t, dialect)
			oldLogDB, oldLogType := LOG_DB, common.LogDatabaseType()
			LOG_DB = db
			common.SetLogDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() {
				LOG_DB = oldLogDB
				common.SetLogDatabaseType(oldLogType)
				initCol()
			})
			require.NoError(t, db.AutoMigrate(&Log{}, &AuditLog{}, &Task{}, &Midjourney{}))

			now := time.Now().Unix()
			require.NoError(t, db.Create(&[]Log{
				{UserId: 1, Type: LogTypeConsume, CreatedAt: now, Quota: 11, PromptTokens: 3, CompletionTokens: 5, ModelName: "Alpha_Model", Username: "Alice", TokenName: "Key!_100%", RequestId: "req-exact"},
				{UserId: 2, Type: LogTypeConsume, CreatedAt: now, Quota: 23, PromptTokens: 13, CompletionTokens: 17, ModelName: "AlphaXModel", Username: "Alicia", TokenName: "KeyXX100x", RequestId: "req-exact-extra"},
			}).Error)
			for _, filter := range []LogFilter{{ModelName: "PHA_"}, {Username: "LIC"}, {TokenName: "!_100%"}, {ModelName: "alpha%model"}} {
				logs, total, err := GetUserLogs(1, filter, 0, 10)
				require.NoError(t, err)
				assert.Equal(t, int64(1), total)
				require.Len(t, logs, 1)
				assert.Equal(t, 1, logs[0].UserId)
			}
			_, _, err := GetUserLogs(1, LogFilter{ModelName: "%"}, 0, 10)
			assert.Error(t, err)
			logs, total, err := GetUserLogs(1, LogFilter{RequestId: "REQ-EX"}, 0, 10)
			require.NoError(t, err)
			assert.Equal(t, int64(1), total)
			assert.Len(t, logs, 1)

			owner := 1
			stat, err := SumUsedQuota(LogTypeConsume, 0, 0, "", "ali", "", 0, "", &owner)
			require.NoError(t, err)
			assert.Equal(t, Stat{Quota: 11, Rpm: 1, Tpm: 8}, stat)
			owner = 2
			stat, err = SumUsedQuota(LogTypeConsume, 0, 0, "", "ali", "", 0, "", &owner)
			require.NoError(t, err)
			assert.Equal(t, Stat{Quota: 23, Rpm: 1, Tpm: 30}, stat)
			owner = 0
			stat, err = SumUsedQuota(LogTypeConsume, 0, 0, "", "ali", "", 0, "", &owner)
			require.NoError(t, err)
			assert.Equal(t, Stat{}, stat)
			stat, err = SumUsedQuota(LogTypeConsume, 0, 0, "", "ali", "", 0, "", nil)
			require.NoError(t, err)
			assert.Equal(t, Stat{Quota: 34, Rpm: 2, Tpm: 38}, stat)
			require.NoError(t, db.Create(&[]AuditLog{
				{EventId: "audit-1", UserId: 1, Username: "Alice!_100%", ActorRole: common.RoleCommonUser},
				{EventId: "audit-2", UserId: 2, Username: "AliceXX100x", ActorRole: common.RoleRootUser},
			}).Error)
			audit, total, err := GetAuditLogs(AuditLogFilter{Username: "ICE!_100%"}, 0, 10, common.RoleAdminUser)
			require.NoError(t, err)
			assert.Equal(t, int64(1), total)
			require.Len(t, audit, 1)
			assert.Equal(t, 1, audit[0].UserId)
			audit, total, err = GetAuditLogs(AuditLogFilter{Username: "alice", UserId: 1}, 0, 10, common.RoleRootUser)
			require.NoError(t, err)
			assert.Equal(t, int64(1), total)
			require.Len(t, audit, 1)
			assert.Equal(t, 1, audit[0].UserId)

			require.NoError(t, db.Create(&[]Task{{TaskID: "ABC!_100%", UserId: 1}, {TaskID: "ABCXX100x", UserId: 2}}).Error)
			params := SyncTaskQueryParams{TaskID: "bc!_100%"}
			assert.Len(t, TaskGetAllTasks(0, 10, params), 1)
			assert.Equal(t, int64(1), TaskCountAllTasks(params))
			assert.Len(t, TaskGetAllUserTask(1, 0, 10, params), 1)
			assert.Zero(t, TaskCountAllUserTask(2, params))
			assert.Empty(t, TaskGetAllUserTask(2, 0, 10, params))
			require.NoError(t, db.Create(&[]Midjourney{{MjId: "ABC!_100%", UserId: 1}, {MjId: "ABCXX100x", UserId: 2}}).Error)
			mjParams := TaskQueryParams{MjID: "bc!_100%"}
			assert.Len(t, GetAllTasks(0, 10, mjParams), 1)
			assert.Equal(t, int64(1), CountAllTasks(mjParams))
			assert.Len(t, GetAllUserTask(1, 0, 10, mjParams), 1)
			assert.Zero(t, CountAllUserTask(2, mjParams))
			assert.Empty(t, GetAllUserTask(2, 0, 10, mjParams))
		})
	}
}

func TestEnsureLogRequestId(t *testing.T) {
	empty := &Log{}
	ensureLogRequestId(empty)
	assert.NotEmpty(t, empty.RequestId, "empty request id should be backfilled")

	existing := &Log{RequestId: "fixed-request-id"}
	ensureLogRequestId(existing)
	assert.Equal(t, "fixed-request-id", existing.RequestId, "existing request id must be preserved")

	assert.NotPanics(t, func() { ensureLogRequestId(nil) })
}

func TestAssignDisplayLogIds(t *testing.T) {
	logs := []*Log{{}, {}, {}}

	assignDisplayLogIds(logs, 0)
	assert.Equal(t, []int{1, 2, 3}, []int{logs[0].Id, logs[1].Id, logs[2].Id})

	assignDisplayLogIds(logs, 20)
	assert.Equal(t, []int{21, 22, 23}, []int{logs[0].Id, logs[1].Id, logs[2].Id})

	assert.NotPanics(t, func() { assignDisplayLogIds(nil, 0) })
}
