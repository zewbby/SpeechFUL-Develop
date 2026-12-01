package authprivacy

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy/protocol"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/commentsnapshot"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
)

func TestCommentBusinessPageProjectionPostgres(t *testing.T) {
	l := commentTextLab(t)
	enableImageLab(t, l)
	ctx := context.Background()
	owner := sessionTestAccount(t, l, "page_owner")
	viewer := sessionTestAccount(t, l, "page_viewer")
	blocked := sessionTestAccount(t, l, "page_blocked")
	ownerID := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "帖子作者").IdentityID
	viewerID := identityChange(t, l.c, viewer.SessionToken, "CREATE", uuid.Nil, "读者").IdentityID
	blockedID := identityChange(t, l.c, blocked.SessionToken, "CREATE", uuid.Nil, "被屏蔽作者").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, ownerID)

	root := preparedComment(t, l, owner.SessionToken, post, ownerID, "")
	blockedReply := preparedComment(t, l, blocked.SessionToken, post, blockedID, root)
	deletedReply := preparedComment(t, l, owner.SessionToken, post, ownerID, root)
	hiddenReply := preparedComment(t, l, owner.SessionToken, post, ownerID, root)
	preparedComment(t, l, blocked.SessionToken, post, blockedID, "")
	blockingPost := commentTextPost(t, l, blocked.SessionToken, blockedID)

	selection, payload := imageFixture(t, "gif")
	image := comments.Intent{
		Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: viewerID.String(),
		RootCommentID: root, TargetCommentID: blockedReply, Body: "带图回复", Image: &selection,
	}
	commandKey := postTestKey(t)
	first := commentTextSend(t, l, viewer.SessionToken, commandKey, image)
	replay := commentTextSend(t, l, viewer.SessionToken, commandKey, image)
	if first.State != "ACCEPTED" || !reflect.DeepEqual(first, replay) {
		t.Fatalf("image command receipt changed on replay: first=%+v replay=%+v", first, replay)
	}
	for range 2 {
		if _, err := l.c.UploadCommentImage(ctx, viewer.SessionToken, image.TaskID, 1, payload, selection.MIME); err != nil {
			t.Fatal(err)
		}
	}
	commentTextPublish(t, l)
	imageID := *commentTextOwn(t, l, viewer.SessionToken, image.TaskID).PublishedCommentID

	text := comments.Intent{
		Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: viewerID.String(),
		RootCommentID: root, TargetCommentID: deletedReply, Body: "保留原回复对象",
	}
	commentTextSend(t, l, viewer.SessionToken, postTestKey(t), text)
	commentTextPublish(t, l)
	textID := *commentTextOwn(t, l, viewer.SessionToken, text.TaskID).PublishedCommentID

	liked := true
	like := comments.Intent{Operation: comments.SetLike, CommentID: root, Liked: &liked}
	commentTextSend(t, l, viewer.SessionToken, postTestKey(t), like)
	commentTextSend(t, l, owner.SessionToken, postTestKey(t), like)
	if _, err := l.c.BlockPostAuthor(ctx, viewer.SessionToken, blockingPost); err != nil {
		t.Fatal(err)
	}
	deletion := commentTextSend(t, l, owner.SessionToken, postTestKey(t), comments.Intent{Operation: comments.DeleteComment, CommentID: deletedReply})
	if deletion.State != "APPLIED" {
		t.Fatal(deletion)
	}
	mustExec(t, l.cp, `UPDATE c_comments.tasks SET moderation_hidden=true WHERE comment_id=$1`, hiddenReply)

	pgConfig := commentsnapshot.DefaultConfig()
	pgConfig.CreateBackend = "postgres"
	pgConfig.ReadRedis = false
	pgConfig.PostgresCursorVersion = 2
	readSingle := func(id string) TextComment {
		t.Helper()
		reply, err := l.c.ReadOneComment(ctx, viewer.SessionToken, post, id)
		if err != nil {
			t.Fatal(err)
		}
		return reply.Value.(TextComment)
	}
	wantImage, wantText := readSingle(imageID), readSingle(textID)
	descriptor, ok := wantImage.Image.(PublishedCommentImage)
	if !ok || descriptor.MediaID != selection.MediaID || descriptor.ContentVersionID == "" || descriptor.MIME != selection.MIME || !descriptor.SaveAllowed ||
		wantImage.ReplyTo != nil || wantImage.TargetCommentID == nil || *wantImage.TargetCommentID != blockedReply {
		t.Fatalf("blocked target or public image descriptor: %+v", wantImage)
	}
	if wantText.ReplyTo == nil || wantText.ReplyTo.CommentID != deletedReply || wantText.IsPostAuthor || wantText.ReplyTo.Author.Nickname != "帖子作者" || wantText.Image != nil {
		t.Fatalf("deleted target or text projection changed: %+v", wantText)
	}

	t.Run("one_sql", func(t *testing.T) {
		tx, err := l.cp.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		counter := &listCountingTx{Tx: tx}
		ids := []uuid.UUID{
			uuid.MustParse(textID), uuid.MustParse(blockedReply), uuid.MustParse(deletedReply),
			uuid.MustParse(imageID), uuid.MustParse(hiddenReply), uuid.New(),
		}
		items, err := readTextComments(ctx, counter, ids, viewer.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		if counter.queries != 1 || !reflect.DeepEqual(items, []TextComment{wantText, wantImage}) {
			t.Fatalf("projection did not preserve order and visibility in one query: queries=%d items=%+v", counter.queries, items)
		}
	})

	for _, mode := range []struct {
		name     string
		prepared bool
		cfg      *commentsnapshot.Config
	}{{name: "legacy"}, {name: "snapshot", cfg: &pgConfig}, {name: "prepared", prepared: true, cfg: &pgConfig}} {
		t.Run(mode.name, func(t *testing.T) {
			l.c.comments.preparedReads, l.c.comments.snapshotConfig = mode.prepared, mode.cfg
			page := snapshotRead(t, l, viewer.SessionToken, CommentQuery{ID: post})
			if len(page.Comments) != 1 || page.TotalCount == nil || *page.TotalCount != 3 {
				t.Fatalf("root membership/count: %+v", page)
			}
			gotRoot := page.Comments[0]
			if gotRoot.ID != root || gotRoot.ReplyCount != 2 || gotRoot.LikeCount != 2 || !gotRoot.LikedByMe || !gotRoot.IsPostAuthor {
				t.Fatalf("root projection: %+v", gotRoot)
			}
			floor := snapshotRead(t, l, viewer.SessionToken, CommentQuery{ID: root, PostID: post, Replies: true})
			if len(floor.Comments) != 2 || floor.NextCursor != nil || floor.RemainingCount == nil || *floor.RemainingCount != 0 {
				t.Fatalf("floor membership/count: %+v", floor)
			}
			gotByID := make(map[string]TextComment, len(floor.Comments))
			for _, item := range floor.Comments {
				gotByID[item.ID] = item
			}
			if !reflect.DeepEqual(gotByID[imageID], wantImage) || !reflect.DeepEqual(gotByID[textID], wantText) {
				t.Fatalf("floor differs from single reads: %+v", floor)
			}
		})
	}

	own, err := l.c.ReadOwnComments(ctx, viewer.SessionToken, viewerID.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	page := own.Value.(OwnCommentsPage)
	if len(page.Items) != 2 || page.NextCursor != nil || !reflect.DeepEqual(page.Items[0], wantText) || !reflect.DeepEqual(page.Items[1], wantImage) {
		t.Fatalf("own comments lost order or projection: %+v", page)
	}
}

func TestCommentBusinessPublicationWakeAndRecoveryPostgres(t *testing.T) {
	l := newPostLab(t)
	ctx := context.Background()
	cfg := CommentConfig{}
	var err error
	cfg.KeyKey, err = random32()
	if err != nil {
		t.Fatal(err)
	}
	cfg.FingerprintKey, err = random32()
	if err != nil {
		t.Fatal(err)
	}
	l.c, err = l.c.WithComments(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	enableImageLab(t, l)
	owner := sessionTestAccount(t, l, "wake_owner")
	writer := sessionTestAccount(t, l, "wake_writer")
	reader := sessionTestAccount(t, l, "wake_reader")
	ownerID := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "帖子作者").IdentityID
	writerID := identityChange(t, l.c, writer.SessionToken, "CREATE", uuid.Nil, "评论作者").IdentityID
	post := commentTextPost(t, l, owner.SessionToken, ownerID)

	startWorker := func(c *Community) (func(), <-chan WorkerObservation) {
		t.Helper()
		settings := DefaultWorkerConfig()
		settings.Interval = 20 * time.Second
		observations := make(chan WorkerObservation, 16)
		worker, err := NewCommunityWorker(c, settings, func(context.Context, uint32, []byte) ([]byte, error) {
			return nil, errors.New("unexpected receipt signing")
		}, func(context.Context, string, protocol.Purpose) error {
			return errors.New("unexpected receipt delivery")
		}, func(event WorkerObservation) {
			if event.Name == "comments" {
				select {
				case observations <- event:
				default:
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		workerCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- worker.Run(workerCtx) }()
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Error("comment worker did not stop")
			}
		}
		t.Cleanup(stop)
		return stop, observations
	}
	waitForScan := func(observations <-chan WorkerObservation, want int) {
		t.Helper()
		timer := time.NewTimer(8 * time.Second)
		defer timer.Stop()
		for {
			select {
			case event := <-observations:
				if event.Failed {
					t.Fatal("comment worker failed")
				}
				if event.Processed == want {
					return
				}
			case <-timer.C:
				t.Fatalf("no comment worker scan with %d candidates before the 20s poll interval", want)
			}
		}
	}
	submit := func(body string, image *postmedia.Selection) (comments.Intent, string, CommentReceipt) {
		t.Helper()
		intent := comments.Intent{Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: writerID.String(), Body: body, Image: image}
		key := postTestKey(t)
		receipt := commentTextSend(t, l, writer.SessionToken, key, intent)
		if receipt.State != "ACCEPTED" {
			t.Fatal(receipt)
		}
		return intent, key, receipt
	}
	readPublished := func(intent comments.Intent) TextComment {
		t.Helper()
		task := commentTextOwn(t, l, writer.SessionToken, intent.TaskID)
		if task.State != comments.Published || task.PublishedCommentID == nil {
			t.Fatalf("worker did not durably publish task: %+v", task)
		}
		public, err := l.c.ReadOneComment(ctx, reader.SessionToken, post, *task.PublishedCommentID)
		if err != nil {
			t.Fatal(err)
		}
		item := public.Value.(TextComment)
		if item.Body != intent.Body {
			t.Fatalf("published body: %+v", item)
		}
		if got := count(t, l.cp, `SELECT count(*) FROM c_inbox.records WHERE account_id=$1 AND kind='COMMENT' AND comment_id=$2`, owner.AccountID, item.ID); got != 1 {
			t.Fatalf("expected one publication notice, got %d", got)
		}
		return item
	}

	stop, observations := startWorker(l.c)
	waitForScan(observations, 0)
	text, key, receipt := submit("文字评论", nil)
	waitForScan(observations, 1)
	if replay := commentTextSend(t, l, writer.SessionToken, key, text); !reflect.DeepEqual(replay, receipt) {
		t.Fatalf("published comment changed its acceptance receipt: %+v", replay)
	}
	readPublished(text)

	selection, payload := imageFixture(t, "gif")
	image, _, _ := submit("图片评论", &selection)
	if task := commentTextOwn(t, l, writer.SessionToken, image.TaskID); task.State != comments.Accepted {
		t.Fatalf("image became publishable before upload: %+v", task)
	}
	if _, err := l.c.UploadCommentImage(ctx, writer.SessionToken, image.TaskID, 1, payload, selection.MIME); err != nil {
		t.Fatal(err)
	}
	waitForScan(observations, 1)
	if item := readPublished(image); item.Image == nil {
		t.Fatalf("published image missing descriptor: %+v", item)
	}
	stop()

	pending, _, _ := submit("重启后发布", nil)
	// A freshly configured service has no access to the previous process's hint.
	fresh, err := l.c.WithComments(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	l.c = fresh
	_, observations = startWorker(fresh)
	waitForScan(observations, 1)
	readPublished(pending)
}
