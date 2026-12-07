package authprivacy

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// A contended write keeps the public unavailable error while carrying its
// database cause, so only the retry classifier can see SQLSTATE 40P01.
func TestUnavailableCausePreservesDeadlockClassification(t *testing.T) {
	deadlock := &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	err := markUnavailable(deadlock)
	if !errors.Is(err, ErrAuthorizationUnavailable) {
		t.Fatalf("public unavailable error was lost: %v", err)
	}
	if err.Error() != ErrAuthorizationUnavailable.Error() {
		t.Fatalf("internal cause leaked into the public message: %q", err.Error())
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
		t.Fatalf("deadlock cause was not preserved: %v", err)
	}
}

// Deadlock victims repeat the whole attempt; every other failure returns at
// once, including a differently coded contention error.
func TestRetryPostDeadlockRetriesOnlyDeadlockVictims(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		want  int
	}{
		{"deadlock victim", &pgconn.PgError{Code: "40P01"}, 2},
		{"lock timeout is not a deadlock", &pgconn.PgError{Code: "55P03"}, 1},
		{"ordinary failure is not retried", errors.New("boom"), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			_, err := retryPostDeadlock(context.Background(), func() (PostResponse, error) {
				calls++
				if calls == 1 {
					return PostResponse{}, markUnavailable(test.cause)
				}
				return PostResponse{}, nil
			})
			if calls != test.want {
				t.Fatalf("attempts = %d, want %d", calls, test.want)
			}
			if test.want == 1 && err == nil {
				t.Fatal("permanent failure was swallowed")
			}
		})
	}
}
