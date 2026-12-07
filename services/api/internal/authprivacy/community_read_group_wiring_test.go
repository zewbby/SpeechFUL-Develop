package authprivacy

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

// labGateNow reads the same clock the Gate uses for group election, so forced
// windows stay exact under both the wall clock and a controlled test clock.
func labGateNow(l *lab) time.Time {
	if l.gate.clock != nil {
		return l.gate.clock()
	}
	return time.Now()
}

// holdLabReadGroupWindow makes the next protected read a group follower with
// half a window of margin so test scheduling cannot promote it to leader.
func holdLabReadGroupWindow(l *lab) {
	l.gate.readCommit.Store(labGateNow(l).Add(-authorizationReadCommitInterval / 2).UnixNano())
}

// forceLabReadGroupLeader makes the next protected read lead its group window
// so per-read checkpoint assertions observe the single leader anchor write.
func forceLabReadGroupLeader(l *lab) {
	l.gate.readCommit.Store(labGateNow(l).Add(-2 * authorizationReadCommitInterval).UnixNano())
}

// waitLabWriteRefresh waits for the detached checkpoint refresh that an elected
// content write starts after its business commit. The single-flight flag is set
// before the write returns, so once all writes are done, waiting for it to clear
// means the independent anchor is no longer moving behind the test.
func waitLabWriteRefresh(t *testing.T, l *lab) {
	t.Helper()
	deadline := time.Now().Add(authorizationWriteRefreshWindow + 5*time.Second)
	for l.gate.writeRefresh.Load() {
		if time.Now().After(deadline) {
			t.Fatal("detached write checkpoint refresh did not settle")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The comment list is a protected read: a group follower validates under the
// shared Gate row and anchor locks, commits its session/snapshot writes, and
// leaves the independent checkpoint to the elected leader.
func TestCommentListReadUsesGateReadGroupPostgres(t *testing.T) {
	l := commentTextLab(t)
	ctx := context.Background()
	owner := sessionTestAccount(t, l, "comment_read_group")
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "评论读组").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, identity)
	commentTextSend(t, l, owner.SessionToken, postTestKey(t), comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: identity.String(), Body: "读组评论"})
	commentTextPublish(t, l)

	holdLabReadGroupWindow(l)
	readCtx, trace := readtiming.Start(ctx)
	page, err := l.c.ReadComments(readCtx, owner.SessionToken, CommentQuery{ID: post})
	if err != nil || len(page.Value.(TextCommentPage).Comments) != 1 {
		t.Fatal("comment read failed", err)
	}
	stages := trace.Snapshot().Stages
	if stages["anchor_write"].Calls != 0 {
		t.Fatalf("comment list follower published a checkpoint: %+v", stages)
	}
	if stages["sql_commit"].Calls != 1 {
		t.Fatalf("comment list follower did not commit its transaction: %+v", stages)
	}
}

// The DM chat directory is a protected read. Sends and receipts keep the
// exclusive final commit.
func TestDMChatDirectoryReadUsesGateReadGroupPostgres(t *testing.T) {
	l := newPostLab(t)
	ctx := context.Background()
	dm, err := l.c.WithDirectMessages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reader := sessionTestAccount(t, l, "dm_read_group_a")
	peer := sessionTestAccount(t, l, "dm_read_group_b")
	readerIdentity := identityChange(t, l.c, reader.SessionToken, "CREATE", uuid.Nil, "私信读组甲").IdentityID
	peerIdentity := identityChange(t, l.c, peer.SessionToken, "CREATE", uuid.Nil, "私信读组乙").IdentityID
	// A new conversation needs a peer-authored source post.
	source := commentTextPost(t, l, peer.SessionToken, peerIdentity)
	sent, err := dm.SendDMText(ctx, reader.SessionToken, uuid.NewString(), DMTextIntent{IdentityID: readerIdentity.String(), PeerID: peerIdentity.String(), SourcePostID: source, Text: "读组私信", Attempt: 1})
	if err != nil || sent.Value.(DMReceipt).State != "SENT" {
		t.Fatal("dm fixture failed", err)
	}

	holdLabReadGroupWindow(l)
	readCtx, trace := readtiming.Start(ctx)
	page, err := dm.ReadDMChatDirectory(readCtx, reader.SessionToken, readerIdentity.String(), "")
	if err != nil || len(page.Value.(DMChatDirectory).Items) != 1 {
		t.Fatal("dm directory read failed", err)
	}
	stages := trace.Snapshot().Stages
	if stages["anchor_write"].Calls != 0 {
		t.Fatalf("dm directory follower published a checkpoint: %+v", stages)
	}
	if stages["sql_commit"].Calls != 1 {
		t.Fatalf("dm directory follower did not commit its transaction: %+v", stages)
	}
}
