package authprivacy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// WorkerConfig gives each durable work class a batch and deadline. Concurrency
// bounds simultaneous work classes, independently of HTTP admission limits.
type WorkerConfig struct {
	Interval     time.Duration
	TaskTimeout  time.Duration
	MaxBackoff   time.Duration
	BatchSize    int
	Concurrency  int
	ReceiptLease time.Duration
	ACKRetention time.Duration
}

func DefaultWorkerConfig() WorkerConfig {
	return WorkerConfig{Interval: 2 * time.Second, TaskTimeout: 15 * time.Second, MaxBackoff: 30 * time.Second, BatchSize: 16, Concurrency: 1, ReceiptLease: 30 * time.Second, ACKRetention: 24 * time.Hour}
}

func (c WorkerConfig) Validate() error {
	if c.Interval < 500*time.Millisecond || c.Interval > time.Minute || c.TaskTimeout < time.Second || c.TaskTimeout > time.Minute || c.MaxBackoff < c.Interval || c.MaxBackoff > 5*time.Minute || c.BatchSize < 1 || c.BatchSize > 100 || c.Concurrency < 1 || c.Concurrency > 8 || c.ReceiptLease < c.TaskTimeout+5*time.Second || c.ReceiptLease > 5*time.Minute || c.ACKRetention < 0 || c.ACKRetention > 30*24*time.Hour {
		return errors.New("invalid durable worker bounds")
	}
	return nil
}

// Observations identify the work class and limits without addresses, keys,
// tokens or receipt contents. Processed reports driven candidates, not committed
// effects; maintenance commands without a count report zero. Observers must not
// log underlying SQL details.
type WorkerObservation struct {
	Name       string
	Processed  int
	Duration   time.Duration
	Failed     bool
	BatchLimit int
}

type WorkerObserver func(WorkerObservation)

type durableTask struct {
	name string
	run  func(context.Context, int) (int, error)
}

type DurableWorker struct {
	config      WorkerConfig
	tasks       []durableTask
	observe     WorkerObserver
	pool        *pgxpool.Pool
	commentWake <-chan struct{}
	commentTask durableTask
	postWake    <-chan struct{}
	postTask    durableTask
}

func NewCommunityWorker(c *Community, config WorkerConfig, sign Signer, receive ReceiptReceiver, observe WorkerObserver) (*DurableWorker, error) {
	if c == nil || sign == nil || receive == nil {
		return nil, errors.New("community worker dependencies are required")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	countTask := func(run func(context.Context, int) (int64, error)) func(context.Context, int) (int, error) {
		return func(ctx context.Context, n int) (int, error) { count, err := run(ctx, n); return int(count), err }
	}
	tasks := []durableTask{
		{"closures", countTask(c.FinalizeDueClosures)},
		{"posts", countTask(c.PublishAcceptedPosts)},
		{"comments", countTask(c.PublishAcceptedComments)},
		{"post_payload_cleanup", countTask(c.CleanupPostPayloads)},
		{"post_edit_image_cleanup", countTask(c.cleanupPostEditImages)},
		{"receipts", func(ctx context.Context, limit int) (int, error) {
			jobs, err := c.ClaimReceiptJobs(ctx, limit, config.ReceiptLease)
			if err != nil {
				return 0, err
			}
			processed := 0
			for _, job := range jobs {
				if err = ctx.Err(); err != nil {
					return processed, err
				}
				err = c.ProcessReceiptJob(ctx, job, sign, receive)
				processed++
				if err != nil && !errors.Is(err, ErrReceiptPending) {
					return processed, err
				}
			}
			return processed, nil
		}},
		{"ack_cleanup", func(ctx context.Context, n int) (int, error) {
			count, err := c.CleanupAcknowledgedBatch(ctx, config.ACKRetention, n)
			return int(count), err
		}},
		{"closure_cleanup", countTask(c.CleanupClosureStatuses)},
		{"session_results_cleanup", countTask(c.CleanupSessionResults)},
		{"sessions_cleanup", countTask(c.CleanupOldSessions)},
		{"devices_cleanup", countTask(c.CleanupRecentDevices)},
		{"recovery_cleanup", countTask(c.CleanupRecoveryState)},
		{"credentials_cleanup", countTask(c.CleanupCredentialState)},
	}
	if c.sharedRate != nil {
		tasks = append(tasks, durableTask{"shared_admission_cleanup", c.CleanupSharedAdmissions})
	}
	if c.recommendation != nil && c.recommendation.installed {
		tasks = append(tasks, durableTask{"recommendation_cleanup", c.CleanRecommendation})
	}
	w := &DurableWorker{config: config, tasks: tasks, observe: observe, pool: c.pool}
	if c.PostsEnabled() {
		w.postWake = c.posts.publicationWake
		w.postTask = durableTask{"posts", countTask(c.publishReadyPosts)}
	}
	if c.CommentsEnabled() {
		w.commentWake = c.comments.publication.wake
		w.commentTask = durableTask{"comments", countTask(c.publishReadyComments)}
	}
	return w, nil
}

func NewVerifierWorker(e *Eligibility, config WorkerConfig, observe WorkerObserver) (*DurableWorker, error) {
	if e == nil {
		return nil, errors.New("verifier worker dependency is required")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	tasks := []durableTask{
		{"mail", e.ResumeQueuedMail},
		{"confirmations", e.ResumePendingConfirmations},
		{"confirmation_cleanup", e.CleanupConfirmations},
		{"otp_cleanup", func(ctx context.Context, n int) (int, error) { return 0, e.CleanupOTP(ctx, n) }},
	}
	return &DurableWorker{config: config, tasks: tasks, observe: observe}, nil
}

func (w *DurableWorker) runTask(ctx context.Context, task durableTask, hinted bool) (WorkerObservation, error) {
	started := time.Now()
	taskCtx, cancel := context.WithTimeout(ctx, w.config.TaskTimeout)
	defer cancel()
	limit := w.config.BatchSize
	if task.name == "recommendation_cleanup" {
		limit = min(limit*2048, 32768)
	}
	if hinted && task.name == "posts" {
		limit = min(limit, postPublicationHintBatchSize)
	}
	count, err := task.run(taskCtx, limit)
	return WorkerObservation{Name: task.name, Processed: count, Duration: time.Since(started), Failed: err != nil, BatchLimit: limit}, err
}

// RunOnce has no overlapping rounds. Context cancellation stops accepting work
// and waits for the bounded in-flight tasks, including their durable finalizers.
func (w *DurableWorker) RunOnce(ctx context.Context) error {
	return w.runRound(ctx, false)
}

// Hints are optional. Leave accepted work to the regular sweeps when an
// extra publication pass would already have to queue for a DB connection.
func (w *DurableWorker) canRunPublicationHint() bool {
	if w.pool == nil {
		return true
	}
	stat := w.pool.Stat()
	return stat.IdleConns() > 0 || stat.TotalConns() < stat.MaxConns()
}

func (w *DurableWorker) runRound(ctx context.Context, hints bool) error {
	if w == nil || w.config.Validate() != nil {
		return errors.New("invalid durable worker")
	}
	jobs := make(chan durableTask)
	var wg sync.WaitGroup
	var lock sync.Mutex
	var postClass, commentClass sync.Mutex
	var failures []error
	run := func(task durableTask, hinted bool) {
		observation, err := w.runTask(ctx, task, hinted)
		lock.Lock()
		defer lock.Unlock()
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", task.name, err))
		}
		if w.observe != nil {
			w.observe(observation)
		}
	}
	// Each queued class gets one bounded turn before a maintenance task.
	// Use the same worker slots and locks as the periodic sweeps.
	tryPublication := func(class *sync.Mutex, wake <-chan struct{}, task durableTask) {
		if !hints || wake == nil || ctx.Err() != nil || !class.TryLock() {
			return
		}
		defer class.Unlock()
		lock.Lock()
		healthy := len(failures) == 0
		lock.Unlock()
		if healthy {
			select {
			case <-wake:
				if w.canRunPublicationHint() {
					run(task, true)
				}
			default:
			}
		}
	}
	concurrency := min(w.config.Concurrency, len(w.tasks))
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range jobs {
				if ctx.Err() != nil {
					return
				}
				switch task.name {
				case "posts":
					postClass.Lock()
					run(task, false)
					postClass.Unlock()
				case "comments":
					commentClass.Lock()
					run(task, false)
					commentClass.Unlock()
				default:
					tryPublication(&commentClass, w.commentWake, w.commentTask)
					tryPublication(&postClass, w.postWake, w.postTask)
					if ctx.Err() == nil {
						run(task, false)
					}
				}
			}
		}()
	}
dispatch:
	for _, task := range w.tasks {
		select {
		case jobs <- task:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.Join(failures...)
}

// Run applies capped exponential backoff after errors. Restarting schedules the
// same persistent operations and never resets their expiry or risk budgets.
func (w *DurableWorker) Run(ctx context.Context) error {
	if w == nil || w.config.Validate() != nil {
		return errors.New("invalid durable worker")
	}
	delay := w.config.Interval
	hints := true
	for {
		if ctx.Err() != nil {
			return nil
		}
		err := w.runRound(ctx, hints)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			delay = w.config.Interval
			hints = true
		} else {
			delay = min(w.config.MaxBackoff, delay*2)
			hints = false
		}
		w.waitForNextRound(ctx, delay, hints)
	}
}

// Prefer the other class after each batch. The fixed deadline preserves
// maintenance progress, including expiry checks, under continuous sends.
func (w *DurableWorker) waitForNextRound(ctx context.Context, delay time.Duration, healthy bool) {
	type publication struct {
		wake <-chan struct{}
		task durableTask
	}
	first, second := publication{task: w.commentTask}, publication{task: w.postTask}
	if healthy {
		first.wake, second.wake = w.commentWake, w.postWake
	}
	deadline := time.Now().Add(delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for ctx.Err() == nil && time.Now().Before(deadline) {
		// If both are ready, select alone can repeatedly choose the same class.
		next := &first
		select {
		case <-first.wake:
		default:
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				return
			case <-first.wake:
			case <-second.wake:
				next = &second
			}
		}
		if !w.canRunPublicationHint() {
			// Sleep until the scheduled sweep even if new hints keep arriving.
			first.wake, second.wake = nil, nil
			continue
		}
		observation, err := w.runTask(ctx, next.task, true)
		if w.observe != nil {
			w.observe(observation)
		}
		if err != nil {
			next.wake = nil // Only the periodic poll retries this class after failure.
		}
		if next == &first {
			first, second = second, first
		}
	}
}
