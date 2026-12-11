package bee_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethersphere/beekeeper/pkg/bee"
	"github.com/ethersphere/beekeeper/pkg/logging"
)

func newStatusClient(t *testing.T, handler http.HandlerFunc) *bee.Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	apiURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := bee.NewClient(bee.ClientOptions{
		APIURL:     apiURL,
		Name:       "bee-0",
		HTTPClient: srv.Client(),
		Logger:     logging.New(io.Discard, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestWaitCommittedDepthBelow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		depths       []int // served in order, the last one repeats; 0 answers with status 500
		interval     time.Duration
		ctxTimeout   time.Duration
		wantWaited   bool
		wantErr      bool
		wantErrIs    error
		wantRequests int64
	}{
		{name: "below", depths: []int{2}, interval: time.Hour, wantRequests: 1},
		{name: "waits until depth drops", depths: []int{3, 4, 2}, interval: time.Millisecond, wantWaited: true, wantRequests: 3},
		{name: "status error", depths: []int{0}, interval: time.Hour, wantErr: true, wantRequests: 1},
		{
			name: "context ends while waiting", depths: []int{3}, interval: time.Hour, ctxTimeout: 50 * time.Millisecond,
			wantWaited: true, wantErr: true, wantErrIs: context.DeadlineExceeded, wantRequests: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int64
			client := newStatusClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/status" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				n := int(requests.Add(1))
				depth := tc.depths[min(n, len(tc.depths))-1]
				if depth == 0 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"committedDepth":%d}`, depth)
			})

			ctx := context.Background()
			if tc.ctxTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxTimeout)
				defer cancel()
			}

			waited, err := client.WaitCommittedDepthBelow(ctx, 3, tc.interval)
			if waited != tc.wantWaited {
				t.Errorf("got waited %v, want %v", waited, tc.wantWaited)
			}
			if (err != nil) != tc.wantErr {
				t.Errorf("got error %v, want error %v", err, tc.wantErr)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Errorf("got error %v, want %v", err, tc.wantErrIs)
			}
			if got := requests.Load(); got != tc.wantRequests {
				t.Errorf("got %d status requests, want %d", got, tc.wantRequests)
			}
		})
	}
}
