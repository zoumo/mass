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
 INSERT INTO issues(created_at,body,creation_key,creation_digest) VALUES
 (?1,json_object('id','mass-i1','title','Board Issue','status','active','revision',1,'createdAt',?1),'board-issue',''),
 (?1,json_object('id','mass-i2','title','Board canceled Issue','status','canceled','revision',1,'createdAt',?1),'board-canceled','');
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES
 ('mass-i1',1,?1,json_object('id','mass-i1-t1','issueId','mass-i1','title','Board pending Ticket','status','pending','revision',1,'createdAt',?1),'board-pending',''),
 ('mass-i1',2,?1,json_object('id','mass-i1-t2','issueId','mass-i1','title','Board completed Ticket','status','completed','revision',1,'createdAt',?1),'board-completed',''),
 ('mass-i1',3,?1,json_object('id','mass-i1-t3','issueId','mass-i1','title','Board second pending Ticket','status','pending','revision',1,'createdAt',?1),'board-pending-2',''),
 ('mass-i2',1,?1,json_object('id','mass-i2-t1','issueId','mass-i2','title','Other Issue Ticket','status','blocked','revision',1,'createdAt',?1),'board-other','')`, at)
	require.NoError(t, err)
}
