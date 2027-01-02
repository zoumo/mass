package core_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func logClaudeFixtureRouteFailure(test *testing.T, data, native, eventID string) {
	test.Helper()
	if !test.Failed() {
		return
	}
	if _, err := os.Stat(filepath.Join(native, "wire.jsonl")); err == nil {
		test.Logf("Claude route %s: native inputs=%d", eventID, len(routerEventSessions(test, native, eventID)))
	} else {
		test.Logf("Claude route %s: native trace unavailable: %v", eventID, err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	if err != nil {
		test.Logf("Claude route %s: open attempt diagnostics: %v", eventID, err)
		return
	}
	defer db.Close()
	var status, outcome, code, reason, acceptance string
	var attempts int
	err = db.QueryRowContext(test.Context(), `SELECT coalesce(delivery_status,''), coalesce(json_array_length(attempts),0),
 coalesce(attempts->>'$[#-1].outcome',''), coalesce(attempts->>'$[#-1].errorCode',''),
 coalesce(attempts->>'$[#-1].errorReason',''), coalesce(attempts->'$[#-1].acceptance','{}')
 FROM internal_events WHERE event_id=?`, eventID).Scan(&status, &attempts, &outcome, &code, &reason, &acceptance)
	if err != nil {
		test.Logf("Claude route %s: read attempt diagnostics: %v", eventID, err)
		return
	}
	test.Logf("Claude route %s: status=%s attempts=%d outcome=%s code=%s reason=%s acceptance=%s",
		eventID, status, attempts, outcome, code, reason, acceptance)
}
