package smoke

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethersphere/bee/v2/pkg/file/redundancy"
	"github.com/ethersphere/bee/v2/pkg/swarm"
	"github.com/ethersphere/beekeeper/pkg/bee"
	"github.com/ethersphere/beekeeper/pkg/logging"
	"github.com/prometheus/client_golang/prometheus"
)

func TestResolveRLevels(t *testing.T) {
	t.Run("empty defaults to single nil level", func(t *testing.T) {
		got := resolveRLevels(nil)
		if len(got) != 1 {
			t.Fatalf("expected 1 level, got %d", len(got))
		}
		if got[0] != nil {
			t.Fatalf("expected nil level, got %v", got[0])
		}
	})

	t.Run("empty non-nil slice defaults to single nil level", func(t *testing.T) {
		got := resolveRLevels([]*redundancy.Level{})
		if len(got) != 1 || got[0] != nil {
			t.Fatalf("expected single nil level, got %v", got)
		}
	})

	t.Run("returns configured levels unchanged", func(t *testing.T) {
		l := redundancy.Level(1)
		in := []*redundancy.Level{&l}
		got := resolveRLevels(in)
		if len(got) != 1 || got[0] != &l {
			t.Fatalf("expected configured levels returned unchanged, got %v", got)
		}
	})
}

func TestRedundancyLevelLabel(t *testing.T) {
	if got := redundancyLevelLabel(nil); got != "not_set" {
		t.Fatalf("nil: expected not_set, got %q", got)
	}
	l := redundancy.Level(2)
	if got := redundancyLevelLabel(&l); got != "2" {
		t.Fatalf("level 2: expected \"2\", got %q", got)
	}
}

func TestCountByteDiff(t *testing.T) {
	tests := []struct {
		name string
		a, b []byte
		want int
	}{
		{"equal", []byte{1, 2, 3}, []byte{1, 2, 3}, 0},
		{"all differ", []byte{1, 2, 3}, []byte{4, 5, 6}, 3},
		{"some differ", []byte{1, 2, 3}, []byte{1, 9, 3}, 1},
		{"shorter b compares min length", []byte{1, 2, 3}, []byte{1, 2}, 0},
		{"shorter a compares min length", []byte{1, 2}, []byte{1, 2, 3}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := countByteDiff(tc.a, tc.b); got != tc.want {
				t.Fatalf("countByteDiff(%v,%v)=%d, want %d", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// statusFails makes the fake node answer a status request with an error.
const statusFails = -1

// node is a fake bee node that serves committed depths and one usable postage
// batch, whose ID is different on every request.
type node struct {
	client         *bee.Client
	statusRequests atomic.Int64
	stampsRequests atomic.Int64
	// number of status requests served before the first stamps request
	statusBeforeStamps atomic.Int64
}

// newNode starts a fake node that serves the given depths in order, repeating
// the last one.
func newNode(t *testing.T, depths []int, stampsFail bool) *node {
	t.Helper()

	return newNodeWithStatus(t, func(i int) int {
		return depths[min(i, len(depths))-1]
	}, stampsFail)
}

// newNodeWithStatus starts a fake node that answers the i-th status request,
// counted from 1, with depth(i).
func newNodeWithStatus(t *testing.T, depth func(i int) int, stampsFail bool) *node {
	t.Helper()

	n := new(node)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		d := depth(int(n.statusRequests.Add(1)))
		if d == statusFails {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"committedDepth":%d}`, d)
	})
	mux.HandleFunc("GET /stamps", func(w http.ResponseWriter, _ *http.Request) {
		i := n.stampsRequests.Add(1)
		if i == 1 {
			n.statusBeforeStamps.Store(n.statusRequests.Load())
		}
		if stampsFail {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"stamps":[{"batchID":"batch-%d","label":"smoke-check","exists":true,"usable":true,"immutableFlag":false,"batchTTL":3600,"utilization":0,"depth":22,"bucketDepth":16}]}`, i)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	apiURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	n.client, err = bee.NewClient(bee.ClientOptions{
		APIURL:     apiURL,
		Name:       "bee-0",
		Retry:      1,
		HTTPClient: srv.Client(),
		Logger:     logging.New(io.Discard, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// fakeTransferrer records the batch of every upload and downloads what was
// uploaded last.
type fakeTransferrer struct {
	batches []string
	data    []byte
}

func (f *fakeTransferrer) Upload(_ context.Context, _ *bee.Client, data []byte, batchID string, _ *redundancy.Level) (swarm.Address, time.Duration, error) {
	f.batches = append(f.batches, batchID)
	f.data = data
	return swarm.ZeroAddress, time.Second, nil
}

func (f *fakeTransferrer) Download(context.Context, *bee.Client, swarm.Address, *redundancy.Level) ([]byte, time.Duration, error) {
	return f.data, time.Second, nil
}

// counter returns the sum of the named counter's samples with the given result.
func counter(t *testing.T, c *Check, name, result string) float64 {
	t.Helper()

	reg := prometheus.NewRegistry()
	reg.MustRegister(c.Report()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}

	var sum float64
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == labelResult && label.GetValue() == result {
					sum += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return sum
}

func TestRunIteration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		maxDepth   uint8
		depths     []int
		stampsFail bool
		fileSizes  []int64
		ctxTimeout time.Duration

		wantErr                bool
		wantBatches            []string // batch of every upload
		wantStatusRequests     int64
		wantStampsRequests     int64
		wantStatusBeforeStamps int64
		wantFailedUploads      float64
		wantFailedBatches      float64
	}{
		{
			name: "no limit", maxDepth: 0, depths: []int{9}, fileSizes: []int64{1, 2},
			wantBatches: []string{"batch-1", "batch-1"}, wantStampsRequests: 1,
		},
		{
			name: "below limit", maxDepth: 3, depths: []int{2}, fileSizes: []int64{1, 2},
			wantBatches: []string{"batch-1", "batch-1"}, wantStatusRequests: 2, wantStampsRequests: 1, wantStatusBeforeStamps: 1,
		},
		{
			name: "waits before first file", maxDepth: 3, depths: []int{3, 3, 2}, fileSizes: []int64{1, 2},
			wantBatches: []string{"batch-1", "batch-1"}, wantStatusRequests: 4, wantStampsRequests: 1, wantStatusBeforeStamps: 3,
		},
		{
			name: "waits before second file", maxDepth: 3, depths: []int{2, 3, 2}, fileSizes: []int64{1, 2},
			wantBatches: []string{"batch-1", "batch-2"}, wantStatusRequests: 3, wantStampsRequests: 2, wantStatusBeforeStamps: 1,
		},
		{
			name: "status error", maxDepth: 3, depths: []int{statusFails, 2}, fileSizes: []int64{1, 2},
			wantBatches: []string{"batch-1"}, wantStatusRequests: 2, wantStampsRequests: 1, wantStatusBeforeStamps: 2, wantFailedUploads: 1,
		},
		{
			name: "node restarts during wait", maxDepth: 3, depths: []int{2, 3, statusFails, 2}, fileSizes: []int64{1, 2, 3},
			wantBatches: []string{"batch-1", "batch-2"}, wantStatusRequests: 4, wantStampsRequests: 2, wantStatusBeforeStamps: 1, wantFailedUploads: 1,
		},
		{
			name: "batch lookup fails after wait", maxDepth: 3, depths: []int{3, 2}, stampsFail: true, fileSizes: []int64{1, 2},
			wantErr: true, wantStatusRequests: 2, wantStampsRequests: 1, wantStatusBeforeStamps: 2, wantFailedBatches: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			n := newNode(t, tc.depths, tc.stampsFail)
			c := newTestCheck(t)
			transfers := new(fakeTransferrer)

			err := c.runIteration(context.Background(), transfers, n.client, n.client, testOptions(tc.maxDepth, tc.fileSizes))
			if (err != nil) != tc.wantErr {
				t.Fatalf("got error %v, want error %v", err, tc.wantErr)
			}
			if !slices.Equal(transfers.batches, tc.wantBatches) {
				t.Errorf("got uploads with batches %v, want %v", transfers.batches, tc.wantBatches)
			}
			if got := n.statusRequests.Load(); got != tc.wantStatusRequests {
				t.Errorf("got %d status requests, want %d", got, tc.wantStatusRequests)
			}
			if got := n.stampsRequests.Load(); got != tc.wantStampsRequests {
				t.Errorf("got %d stamps requests, want %d", got, tc.wantStampsRequests)
			}
			if got := n.statusBeforeStamps.Load(); got != tc.wantStatusBeforeStamps {
				t.Errorf("got %d status requests before the first stamps request, want %d", got, tc.wantStatusBeforeStamps)
			}
			if got := counter(t, c, "beekeeper_check_smoke_upload_total", resultError); got != tc.wantFailedUploads {
				t.Errorf("got %v failed uploads, want %v", got, tc.wantFailedUploads)
			}
			if got := counter(t, c, "beekeeper_check_smoke_batch_total", resultError); got != tc.wantFailedBatches {
				t.Errorf("got %v failed batches, want %v", got, tc.wantFailedBatches)
			}
		})
	}
}

// TestRunIterationEndsWhileWaiting verifies that a run whose duration expires at
// the limit neither looks up a batch nor counts a failed upload.
func TestRunIterationEndsWhileWaiting(t *testing.T) {
	t.Parallel()

	n := newNode(t, []int{3}, false)
	c := newTestCheck(t)
	transfers := new(fakeTransferrer)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	o := testOptions(3, []int64{1, 2})
	o.CommittedDepthCheckWait = time.Hour
	if err := c.runIteration(ctx, transfers, n.client, n.client, o); err != nil {
		t.Fatalf("got error %v, want nil", err)
	}
	if len(transfers.batches) != 0 {
		t.Errorf("got %d uploads, want 0", len(transfers.batches))
	}
	if got := n.stampsRequests.Load(); got != 0 {
		t.Errorf("got %d stamps requests, want 0", got)
	}
	if got := counter(t, c, "beekeeper_check_smoke_upload_total", resultError); got != 0 {
		t.Errorf("got %v failed uploads, want 0", got)
	}
}

// TestRunIterationNodeRestart verifies that a node that is briefly unavailable
// costs one file, not all the remaining ones.
func TestRunIterationNodeRestart(t *testing.T) {
	t.Parallel()

	const downtime = 20 * time.Millisecond

	var firstRequest atomic.Pointer[time.Time]
	n := newNodeWithStatus(t, func(int) int {
		now := time.Now()
		firstRequest.CompareAndSwap(nil, &now)
		if now.Sub(*firstRequest.Load()) < downtime {
			return statusFails
		}
		return 2
	}, false)
	c := newTestCheck(t)
	transfers := new(fakeTransferrer)

	o := testOptions(3, []int64{1, 2, 3, 4})
	o.TxOnErrWait = 5 * downtime
	if err := c.runIteration(context.Background(), transfers, n.client, n.client, o); err != nil {
		t.Fatalf("got error %v, want nil", err)
	}
	if got := len(transfers.batches); got != 3 {
		t.Errorf("got %d uploads, want 3", got)
	}
	if got := counter(t, c, "beekeeper_check_smoke_upload_total", resultError); got != 1 {
		t.Errorf("got %v failed uploads, want 1", got)
	}
}

func newTestCheck(t *testing.T) *Check {
	t.Helper()

	c, ok := NewCheck(logging.New(io.Discard, 0)).(*Check)
	if !ok {
		t.Fatal("NewCheck did not return a *Check")
	}
	return c
}

func testOptions(maxDepth uint8, fileSizes []int64) Options {
	return Options{
		FileSizes:               fileSizes,
		PostageTTL:              time.Hour,
		PostageDepth:            22,
		PostageLabel:            "smoke-check",
		UploadTimeout:           time.Minute,
		DownloadTimeout:         time.Minute,
		MaxCommittedDepth:       maxDepth,
		CommittedDepthCheckWait: time.Millisecond,
	}
}
