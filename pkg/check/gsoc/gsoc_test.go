package gsoc_test

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/ethersphere/bee/v2/pkg/crypto"
	"github.com/ethersphere/bee/v2/pkg/swarm"
	"github.com/ethersphere/beekeeper/pkg/check/gsoc"
)

func TestIsClosest(t *testing.T) {
	t.Parallel()

	target := mustParseAddress(t, "ff00000000000000000000000000000000000000000000000000000000000000")
	// address has proximity order 10 to target.
	address := mustParseAddress(t, "ff20000000000000000000000000000000000000000000000000000000000000")
	if po := swarm.Proximity(address.Bytes(), target.Bytes()); po != 10 {
		t.Fatalf("test setup: want proximity order 10, got %d", po)
	}

	for _, tc := range []struct {
		name   string
		others []swarm.Address
		minPO  uint8
		want   bool
	}{
		{name: "no other overlays", minPO: 8, want: true},
		{name: "below the minimum proximity order", minPO: 11, want: false},
		{
			name:   "other overlay with a lower proximity order",
			others: []swarm.Address{mustParseAddress(t, "ff80000000000000000000000000000000000000000000000000000000000000")}, // 8
			minPO:  8,
			want:   true,
		},
		{
			name:   "other overlay with the same proximity order",
			others: []swarm.Address{mustParseAddress(t, "ff00000000000000000000000000000000000000000000000000000000000001")}, // 10
			minPO:  8,
			want:   false,
		},
		{
			name:   "other overlay with a higher proximity order",
			others: []swarm.Address{mustParseAddress(t, "ff20000000000000000000000000000000000000000000000000000000000001")}, // 31
			minPO:  8,
			want:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := gsoc.IsClosest(address, target, tc.others, tc.minPO); got != tc.want {
				t.Fatalf("want %v, got %v", tc.want, got)
			}
		})
	}
}

// TestMineResourceID checks that, with no other overlays, the mined SOC address
// has at least the minimum proximity order to the target.
func TestMineResourceID(t *testing.T) {
	t.Parallel()

	privKey, err := crypto.GenerateSecp256k1Key()
	if err != nil {
		t.Fatal(err)
	}
	target := mustParseAddress(t, "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899")

	minPO := uint8(8)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	resourceID, address, _, err := gsoc.MineResourceID(ctx, target, nil, privKey, minPO)
	if err != nil {
		t.Fatalf("MineResourceID: %v", err)
	}
	if len(resourceID) != 32 {
		t.Fatalf("want a 32-byte resource id, got %d bytes", len(resourceID))
	}
	if po := swarm.Proximity(address.Bytes(), target.Bytes()); po < minPO {
		t.Fatalf("soc address %s: proximity order to the target is %d, want at least %d", address, po, minPO)
	}
}

// TestMineResourceIDClosestToListener checks that no other overlay is closer
// to the mined SOC address than the listener. The overlay prefixes are from
// bee-light-testnet: ten of twenty start with 00 and the closest pair
// (001d5657..., 001fb101...) shares 14 bits.
func TestMineResourceIDClosestToListener(t *testing.T) {
	t.Parallel()

	// A fixed key makes the search deterministic.
	privKey, err := crypto.DecodeSecp256k1PrivateKey(mustDecodeHex(t, "634fb5a872396d9693e5c9f9d7233cfa93f395c093371017ff44aa9ae6564cdd"))
	if err != nil {
		t.Fatal(err)
	}

	listener := mustParseAddress(t, "001d5657aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	others := []swarm.Address{
		mustParseAddress(t, "001fb101bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), // shares 14 bits
		mustParseAddress(t, "00354d77cccccccccccccccccccccccccccccccccccccccccccccccccccccccc"),
		mustParseAddress(t, "0057c62adddddddddddddddddddddddddddddddddddddddddddddddddddddddd"),
		mustParseAddress(t, "00be3b45eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"),
		mustParseAddress(t, "000a0000ffffffffffffffffffffffffffffffffffffffffffffffffffffffff"),
		mustParseAddress(t, "c8f6b81511111111111111111111111111111111111111111111111111111111"),
	}
	if po := swarm.Proximity(listener.Bytes(), others[0].Bytes()); po != 14 {
		t.Fatalf("test setup: want the closest pair to share 14 bits, got %d", po)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	minPO := uint8(8)
	resourceID, address, attempts, err := gsoc.MineResourceID(ctx, listener, others, privKey, minPO)
	if err != nil {
		t.Fatalf("MineResourceID: %v", err)
	}
	if len(resourceID) != 32 {
		t.Fatalf("want a 32-byte resource id, got %d bytes", len(resourceID))
	}
	if attempts == 0 {
		t.Fatal("want a positive number of attempts")
	}

	listenerPO := swarm.Proximity(address.Bytes(), listener.Bytes())
	if listenerPO < minPO {
		t.Fatalf("soc address %s: proximity order to the listener is %d, want at least %d", address, listenerPO, minPO)
	}
	for _, o := range others {
		if po := swarm.Proximity(address.Bytes(), o.Bytes()); po >= listenerPO {
			t.Fatalf("soc address %s: proximity order to overlay %s is %d, to the listener %s is %d; want the listener strictly closer", address, o, po, listener, listenerPO)
		}
	}
}

// TestMineResourceIDContextDone checks that mining stops when ctx ends. The
// other overlay shares 31 bits (swarm.MaxPO) with the listener, so no resource
// id can match.
func TestMineResourceIDContextDone(t *testing.T) {
	t.Parallel()

	privKey, err := crypto.GenerateSecp256k1Key()
	if err != nil {
		t.Fatal(err)
	}

	listener := mustParseAddress(t, "001d5657aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	maxPOOverlay := mustParseAddress(t, "001d5656aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	_, _, _, err = gsoc.MineResourceID(ctx, listener, []swarm.Address{maxPOOverlay}, privKey, 8)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want %v, got %v", context.DeadlineExceeded, err)
	}
}

func TestWaitForMessage(t *testing.T) {
	t.Parallel()

	t.Run("skips other messages", func(t *testing.T) {
		t.Parallel()
		messages := make(chan string, 3)
		messages <- "data 0" // a repeated delivery of an earlier message
		messages <- "data 0"
		messages <- "data 1"
		if err := gsoc.WaitForMessage(t.Context(), messages, "data 1", 5*time.Second); err != nil {
			t.Fatalf("want no error, got %v", err)
		}
	})

	t.Run("websocket closed", func(t *testing.T) {
		t.Parallel()
		messages := make(chan string, 1)
		messages <- "data 0"
		close(messages)
		err := gsoc.WaitForMessage(t.Context(), messages, "data 1", 5*time.Second)
		if !errors.Is(err, gsoc.ErrMessageNotReceived) {
			t.Fatalf("want %v, got %v", gsoc.ErrMessageNotReceived, err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		err := gsoc.WaitForMessage(t.Context(), make(chan string), "data 1", 10*time.Millisecond)
		if !errors.Is(err, gsoc.ErrMessageNotReceived) {
			t.Fatalf("want %v, got %v", gsoc.ErrMessageNotReceived, err)
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := gsoc.WaitForMessage(ctx, make(chan string), "data 1", 5*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want %v, got %v", context.Canceled, err)
		}
	})

	// The listener closes the channel when ctx ends; the context error must
	// win.
	t.Run("context canceled and websocket closed", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		messages := make(chan string)
		close(messages)
		for range 100 {
			err := gsoc.WaitForMessage(ctx, messages, "data 1", 5*time.Second)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("want %v, got %v", context.Canceled, err)
			}
		}
	})
}

func mustParseAddress(t *testing.T, s string) swarm.Address {
	t.Helper()
	a, err := swarm.ParseHexAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
