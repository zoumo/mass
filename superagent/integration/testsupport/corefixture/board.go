package corefixture

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func SeedBoard(t *testing.T, fixture *Fixture) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(fixture.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	at := model.Now()
	_, err = db.ExecContext(t.Context(), `
 INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES
 ('issue',NULL,'Board Issue','','active',1,?1,?1,'board-issue'),
 ('issue',NULL,'Board canceled Issue','','canceled',1,?1,?1,'board-canceled'),
 ('ticket','mass-i1','Board pending Ticket','','pending',1,?1,?1,'board-pending'),
 ('ticket','mass-i1','Board completed Ticket','','completed',1,?1,?1,'board-completed'),
 ('ticket','mass-i1','Board second pending Ticket','','pending',1,?1,?1,'board-pending-2'),
 ('ticket','mass-i2','Other Issue Ticket','','blocked',1,?1,?1,'board-other'),
 ('issue',NULL,'Paged parent','','active',1,?1,?1,'board-parent');
 WITH RECURSIVE children(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM children WHERE n<51)
 INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key)
 SELECT 'ticket','mass-i7','Paged child '||n,'','canceled',7,'2025-01-01','2025-01-01','paged-'||n FROM children`, at)
	require.NoError(t, err)
}
