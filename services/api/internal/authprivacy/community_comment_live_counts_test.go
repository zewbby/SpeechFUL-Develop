package authprivacy

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
)

// The acceptance budget reads a trigger-maintained row instead of counting
// every retained attempt. Cover each liveness transition once and prove the
// maintained row always equals the canonical definition.
func TestCommentLiveCountMaintenancePostgres(t *testing.T) {
	l := commentTextLab(t)
	ctx := context.Background()
	owner := sessionTestAccount(t, l, "ct_live_count")
	id := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "计数身份").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, id)
	live := func() int {
		t.Helper()
		var n int
		if e := l.cp.QueryRow(ctx, `SELECT COALESCE((SELECT live_count FROM c_comments.owner_live_counts WHERE owner_account_id=$1),0)`, owner.AccountID).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	canonical := func() int {
		t.Helper()
		return count(t, l.cp, `SELECT count(*) FROM c_comments.tasks t JOIN c_comments.attempts x USING(task_id)
 WHERE t.owner_account_id=$1 AND t.owner_visible
 AND x.version=(SELECT max(version) FROM c_comments.attempts WHERE task_id=t.task_id)
 AND x.state IN ('ACCEPTED','FAILED')`, owner.AccountID)
	}
	assertLive := func(want int) {
		t.Helper()
		if got := live(); got != want {
			t.Fatalf("maintained live count %d != %d", got, want)
		}
		if got := canonical(); got != want {
			t.Fatalf("canonical live count %d != %d", got, want)
		}
	}
	failAttempt := func(task string) {
		t.Helper()
		mustExec(t, l.cp, `UPDATE c_comments.attempts SET state='FAILED',terminal_at=clock_timestamp(),failure_code='PUBLICATION_FAILED' WHERE task_id=$1 AND version=1 AND state='ACCEPTED'`, task)
	}
	assertLive(0)
	first := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: id.String(), Body: "第一条"}
	commentTextSend(t, l, owner.SessionToken, postTestKey(t), first)
	second := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: id.String(), Body: "第二条"}
	commentTextSend(t, l, owner.SessionToken, postTestKey(t), second)
	assertLive(2)
	// ACCEPTED->FAILED stays live and the retry insert (version 2) must not
	// count the task twice.
	failAttempt(first.TaskID)
	assertLive(2)
	retry := comments.Intent{Operation: comments.Retry, TaskID: first.TaskID, ExpectedAttemptVersion: 1, Body: "重试正文"}
	if r := commentTextSend(t, l, owner.SessionToken, postTestKey(t), retry); r.AttemptVersion != 2 {
		t.Fatalf("retry receipt %+v", r)
	}
	assertLive(2)
	// Publication is the only attempt-side decrement.
	commentTextPublish(t, l)
	assertLive(0)
	// Abandoning a failed task decrements through the task hook.
	third := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: id.String(), Body: "第三条"}
	commentTextSend(t, l, owner.SessionToken, postTestKey(t), third)
	failAttempt(third.TaskID)
	assertLive(1)
	abandon := comments.Intent{Operation: comments.Abandon, TaskID: third.TaskID, ExpectedAttemptVersion: 1}
	if r := commentTextSend(t, l, owner.SessionToken, postTestKey(t), abandon); r.State != "APPLIED" {
		t.Fatalf("abandon receipt %+v", r)
	}
	assertLive(0)
	// The budget reads the maintained row.
	mustExec(t, l.cp, `UPDATE c_comments.owner_live_counts SET live_count=128 WHERE owner_account_id=$1`, owner.AccountID)
	atLimit := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: id.String(), Body: "超限"}
	// The frozen receipt vocabulary maps the budget refusal to PERMISSION_DENIED.
	if r := commentTextSend(t, l, owner.SessionToken, postTestKey(t), atLimit); r.State != "REJECTED" || r.ErrorCode != "PERMISSION_DENIED" {
		t.Fatalf("budget receipt %+v", r)
	}
	mustExec(t, l.cp, `UPDATE c_comments.owner_live_counts SET live_count=0 WHERE owner_account_id=$1`, owner.AccountID)
	after := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: id.String(), Body: "恢复"}
	if r := commentTextSend(t, l, owner.SessionToken, postTestKey(t), after); r.State != "ACCEPTED" {
		t.Fatalf("acceptance after budget release %+v", r)
	}
	assertLive(1)
}
