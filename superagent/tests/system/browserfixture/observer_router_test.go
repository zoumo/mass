package browserfixture

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

// Give two real requests the same registration time in the isolated browser
// database. Source Message timestamps and every other delivery stay untouched.
func tieBrowserRouterRegistrations(t *testing.T, f *corefixture.Fixture) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	result, err := db.ExecContext(t.Context(), `UPDATE internal_events SET created_at=(
 SELECT d.created_at FROM routing_events d JOIN trigger_messages m ON m.id=d.message_id
 WHERE m.native_id='browser-53' AND d.kind='route_request'
 ) WHERE event_id=(SELECT json_extract(body,'$.eventId') FROM trigger_messages WHERE native_id='browser-54')`)
	require.NoError(t, err)
	count, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}
