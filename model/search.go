package model

import (
	"database/sql/driver"
	"strings"

	"github.com/QuantumNous/new-api/common"
	sqlite "github.com/glebarez/go-sqlite"
)

func init() {
	// SQLite's built-in LOWER only folds ASCII. Keep this local to console
	// search; changing the built-in would also change identity lookups.
	sqlite.MustRegisterDeterministicScalarFunction("search_lower", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch value := args[0].(type) {
		case string:
			return strings.ToLower(value), nil
		case []byte:
			return strings.ToLower(string(value)), nil
		default:
			return args[0], nil
		}
	})
}

var searchLiteralEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func searchContainsPattern(input string) string {
	return "%" + searchLiteralEscaper.Replace(strings.TrimSpace(input)) + "%"
}

// Some older search boxes accept an explicit % pattern. Plain text defaults
// to contains, while callers using those patterns retain the wildcard limits.
func searchWildcardOrContainsPattern(input string) (string, error) {
	input = strings.TrimSpace(input)
	if strings.Contains(input, "%") {
		return sanitizeLikePattern(input)
	}
	return searchContainsPattern(input), nil
}

// column is a SQL expression supplied by the caller, never by the request.
func searchLikeConditionForDB(column string, dbType common.DatabaseType) string {
	fold := "LOWER"
	if dbType == common.DatabaseTypeSQLite {
		fold = "search_lower"
	}
	return fold + "(" + column + ") LIKE " + fold + "(?) ESCAPE '!'"
}

func searchLikeCondition(column string) string {
	return searchLikeConditionForDB(column, common.MainDatabaseType())
}
