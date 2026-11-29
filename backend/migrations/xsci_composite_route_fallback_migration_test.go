package migrations

// [OXSCI] P198 T8: the fallback column on composite routes is add-only.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXSciCompositeRouteFallbackMigration(t *testing.T) {
	content, err := FS.ReadFile("253_xsci_composite_route_fallback.sql")
	require.NoError(t, err)

	sql := strings.Join(strings.Fields(string(content)), " ")
	require.Contains(t, sql, "ALTER TABLE composite_model_routes ADD COLUMN IF NOT EXISTS fallback BOOLEAN NOT NULL DEFAULT FALSE;")
	upper := strings.ToUpper(sql)
	for _, forbidden := range []string{"DROP ", "UPDATE ", "DELETE ", "RENAME "} {
		require.NotContains(t, upper, forbidden, "the migration only adds the column")
	}
}
