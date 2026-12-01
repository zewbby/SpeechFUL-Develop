package authprivacy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
)

type commentBatchTestResult struct {
	processed int64
	err       error
}

func TestCommentBusinessPublicationBatchConcurrentWorkersPostgres(t *testing.T) {
	l := commentTextLab(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner := sessionTestAccount(t, l, "batch_pub_owner")
	writer := sessionTestAccount(t, l, "batch_pub_writer")
	ownerID := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "批次原作者").IdentityID
	writerID := identityChange(t, l.c, writer.SessionToken, "CREATE", uuid.Nil, "批次回复作者").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, ownerID)
	hidden := commentTextPost(t, l, owner.SessionToken, ownerID)
	root := preparedComment(t, l, writer.SessionToken, post, writerID, "")

	// The same batch includes authors who are also each other's recipients.
	reply := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: ownerID.String(), RootCommentID: root, TargetCommentID: root, Body: "楼主回复"}
	other := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: writerID.String(), Body: "跨作者评论"}
	unavailable := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: hidden, IdentityID: writerID.String(), Body: "发布前已隐藏"}
	commentTextSend(t, l, owner.SessionToken, postTestKey(t), reply)
	commentTextSend(t, l, writer.SessionToken, postTestKey(t), other)
	commentTextSend(t, l, writer.SessionToken, postTestKey(t), unavailable)
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, hidden)

	hold, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background())
	if _, err = hold.Exec(ctx, `SELECT 1 FROM c_auth.accounts WHERE account_id=$1 FOR UPDATE`, owner.AccountID); err != nil {
		t.Fatal(err)
	}
	result := make(chan commentBatchTestResult, 2)
	for range 2 {
		go func() {
			n, err := l.c.PublishAcceptedComments(ctx, 16)
			result <- commentBatchTestResult{n, err}
		}()
	}
	// A second row-lock waiter can queue on a tuple while the first waits
	// on a transaction ID. Both workers must have selected work here.
	deadline, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	for {
		var waiting int
		err = l.cp.QueryRow(deadline, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting)
		if err != nil {
			t.Fatalf("both publishers did not overlap: %v", err)
		}
		if waiting >= 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err = hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case value := <-result:
			if value.err != nil {
				t.Fatalf("overlapping publishers: %+v", value)
			}
		case <-ctx.Done():
			t.Fatal("overlapping publishers did not finish", ctx.Err())
		}
	}

	for _, published := range []struct {
		intent    comments.Intent
		actor     [32]byte
		recipient uuid.UUID
	}{{reply, owner.SessionToken, writer.AccountID}, {other, writer.SessionToken, owner.AccountID}} {
		task := commentTextOwn(t, l, published.actor, published.intent.TaskID)
		if task.State != comments.Published || task.PublishedCommentID == nil {
			t.Fatalf("expected terminal publication: %+v", task)
		}
		if notices := count(t, l.cp, `SELECT count(*) FROM c_inbox.records WHERE kind='COMMENT' AND account_id=$1 AND comment_id=$2`, published.recipient, *task.PublishedCommentID); notices != 1 {
			t.Fatalf("expected exactly one publication notice, got %d", notices)
		}
	}
	failed := commentTextOwn(t, l, writer.SessionToken, unavailable.TaskID)
	if failed.State != comments.Failed || failed.FailureCode == nil || *failed.FailureCode != string(comments.FailurePostUnavailable) || failed.PublishedCommentID != nil {
		t.Fatalf("unavailable comment did not fail independently: %+v", failed)
	}
	if notices := count(t, l.cp, `SELECT count(*) FROM c_moderation.notifications WHERE kind='COMMENT_FAILURE' AND resource_id=$1 AND account_id=$2`, unavailable.TaskID, writer.AccountID); notices != 1 {
		t.Fatalf("expected exactly one failure notice, got %d", notices)
	}
}

func TestCommentBusinessPublicationBatchErrorKeepsPrefixPostgres(t *testing.T) {
	l := commentTextLab(t)
	ctx := context.Background()
	owner := sessionTestAccount(t, l, "batch_error_owner")
	writer := sessionTestAccount(t, l, "batch_error_writer")
	ownerID := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "帖子作者").IdentityID
	writerID := identityChange(t, l.c, writer.SessionToken, "CREATE", uuid.Nil, "发送作者").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, ownerID)

	tasks := [3]string{}
	for i := range tasks {
		tasks[i] = uuid.NewString()
		in := comments.Intent{Operation: comments.Create, TaskID: tasks[i], PostID: post, IdentityID: writerID.String(), Body: "发送校验"}
		if receipt := commentTextSend(t, l, writer.SessionToken, postTestKey(t), in); receipt.State != "ACCEPTED" {
			t.Fatal(receipt)
		}
	}
	rows, err := l.cp.Query(ctx, `SELECT task_id::text FROM c_comments.attempts WHERE state='ACCEPTED' ORDER BY accepted_at,task_id`)
	if err != nil {
		t.Fatal(err)
	}
	ordered, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ordered) != len(tasks) {
		t.Fatalf("publication candidate order has %d tasks: %v", len(ordered), err)
	}
	copy(tasks[:], ordered)
	mustExec(t, l.cp, `CREATE TABLE c_comments.batch_test_blocked(task_id uuid PRIMARY KEY);
CREATE FUNCTION c_comments.batch_test_raise() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NEW.state='PUBLISHED' AND EXISTS(SELECT 1 FROM c_comments.batch_test_blocked WHERE task_id=NEW.task_id) THEN
		RAISE EXCEPTION 'synthetic write failure' USING ERRCODE='P0001';
	END IF;
	RETURN NEW;
END $$;
CREATE TRIGGER batch_test_injected_error BEFORE UPDATE ON c_comments.attempts
	FOR EACH ROW EXECUTE FUNCTION c_comments.batch_test_raise()`)
	mustExec(t, l.cp, `INSERT INTO c_comments.batch_test_blocked VALUES($1)`, tasks[1])

	n, err := l.c.PublishAcceptedComments(ctx, 16)
	var sqlErr *pgconn.PgError
	if n != 1 || !errors.As(err, &sqlErr) || sqlErr.Code != "P0001" {
		t.Fatalf("publication did not preserve a successful prefix: processed=%d err=%v", n, err)
	}
	for i, want := range []comments.TaskState{comments.Published, comments.Accepted, comments.Accepted} {
		if task := commentTextOwn(t, l, writer.SessionToken, tasks[i]); task.State != want {
			t.Fatalf("task %d state=%s want=%s", i, task.State, want)
		}
	}
	if notices := count(t, l.cp, `SELECT count(*) FROM c_inbox.records WHERE kind='COMMENT' AND account_id=$1`, owner.AccountID); notices != 1 {
		t.Fatalf("rolled-back group duplicated or leaked notices: %d", notices)
	}

	mustExec(t, l.cp, `DROP TRIGGER batch_test_injected_error ON c_comments.attempts`)
	if n, err = l.c.PublishAcceptedComments(ctx, 16); n != 2 || err != nil {
		t.Fatalf("retry did not publish the remaining two: processed=%d err=%v", n, err)
	}
	if notices := count(t, l.cp, `SELECT count(*) FROM c_inbox.records WHERE kind='COMMENT' AND account_id=$1`, owner.AccountID); notices != len(tasks) {
		t.Fatalf("expected exactly one notice for each publication, got %d", notices)
	}
}

func TestCommentBusinessPublicationBatchFinalGatePostgres(t *testing.T) {
	l := commentTextLab(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner := sessionTestAccount(t, l, "batch_gate_owner")
	writer := sessionTestAccount(t, l, "batch_gate_writer")
	ownerID := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "帖子作者").IdentityID
	writerID := identityChange(t, l.c, writer.SessionToken, "CREATE", uuid.Nil, "发出评论").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, ownerID)
	for range 2 {
		in := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: writerID.String(), Body: "等待最终授权"}
		if receipt := commentTextSend(t, l, writer.SessionToken, postTestKey(t), in); receipt.State != "ACCEPTED" {
			t.Fatal(receipt)
		}
	}

	hold, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background())
	if _, err = hold.Exec(ctx, `SELECT 1 FROM c_auth.accounts WHERE account_id=$1 FOR UPDATE`, owner.AccountID); err != nil {
		t.Fatal(err)
	}
	result := make(chan commentBatchTestResult, 1)
	go func() {
		n, err := l.c.PublishAcceptedComments(ctx, 16)
		result <- commentBatchTestResult{n, err}
	}()
	waitLock(t, l.cp, "transactionid", 1)
	if err = l.gate.Freeze(ctx, "publication batch final gate"); err != nil {
		t.Fatal("publication account wait occupied the gate", err)
	}
	if err = hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case value := <-result:
		if value.processed != 0 || !errors.Is(value.err, ErrAuthorizationUnavailable) {
			t.Fatalf("frozen gate allowed publication: %+v", value)
		}
	case <-ctx.Done():
		t.Fatal("publisher did not finish", ctx.Err())
	}
	if pending := count(t, l.cp, `SELECT count(*) FROM c_comments.attempts WHERE state='ACCEPTED'`); pending != 2 {
		t.Fatalf("expected two pending comments after freeze, got %d", pending)
	}
	if notices := count(t, l.cp, `SELECT count(*) FROM c_inbox.records WHERE kind='COMMENT' AND account_id=$1`, owner.AccountID); notices != 0 {
		t.Fatalf("frozen publication created %d notices", notices)
	}
}
