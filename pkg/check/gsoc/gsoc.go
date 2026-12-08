package gsoc

import (
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ethersphere/bee/v2/pkg/cac"
	"github.com/ethersphere/bee/v2/pkg/crypto"
	"github.com/ethersphere/bee/v2/pkg/soc"
	"github.com/ethersphere/bee/v2/pkg/swarm"
	"github.com/ethersphere/beekeeper/pkg/bee"
	"github.com/ethersphere/beekeeper/pkg/beekeeper"
	"github.com/ethersphere/beekeeper/pkg/logging"
	"github.com/ethersphere/beekeeper/pkg/orchestration"
	"github.com/ethersphere/beekeeper/pkg/random"
	"github.com/ethersphere/beekeeper/pkg/wslistener"
	"golang.org/x/sync/errgroup"
)

// Options represents check options
type Options struct {
	PostageTTL   time.Duration
	PostageDepth uint64
	PostageLabel string
	Chunks       int
}

// NewDefaultOptions returns new default options
func NewDefaultOptions() Options {
	return Options{
		PostageTTL:   24 * time.Hour,
		PostageDepth: 22,
		PostageLabel: "test-label",
		Chunks:       3,
	}
}

const (
	// minListenerPO is the minimum proximity order of a mined SOC address to
	// the listener.
	minListenerPO = uint8(8)
	// miningTimeout limits the search for one resource id.
	miningTimeout = time.Minute
	// messageTimeout is the wait for each message in the sequential part.
	messageTimeout = time.Minute
	// parallelTimeout is the wait for all messages in the parallel part,
	// counted from the start of the uploads.
	parallelTimeout = 3 * time.Minute
)

// compile check whether Check implements interface
var _ beekeeper.Action = (*Check)(nil)

// Check instance.
type Check struct {
	logger logging.Logger
}

// NewCheck returns a new check instance.
func NewCheck(logger logging.Logger) beekeeper.Action {
	return &Check{
		logger: logger,
	}
}

// Run uploads GSOC messages on one full node and checks that the closest full
// node receives them on a websocket: first one at a time, then in parallel.
func (c *Check) Run(ctx context.Context, cluster orchestration.Cluster, opts any) (err error) {
	o, ok := opts.(Options)
	if !ok {
		return fmt.Errorf("invalid options type")
	}

	if o.Chunks <= 0 {
		return fmt.Errorf("chunks must be greater than 0")
	}

	rnd := random.PseudoGenerator(time.Now().UnixNano())
	fullNodeClients, err := cluster.ShuffledFullNodeClients(ctx, rnd)
	if err != nil {
		return err
	}

	if len(fullNodeClients) < 2 {
		return fmt.Errorf("gsoc test require at least 2 full nodes")
	}

	uploadClient := fullNodeClients[0]
	listenClient, err := cluster.ClosestFullNodeClient(ctx, uploadClient)
	if err != nil {
		return err
	}

	addresses, err := listenClient.Addresses(ctx)
	if err != nil {
		return fmt.Errorf("listener addresses: %w", err)
	}

	clusterOverlays, err := cluster.FlattenOverlays(ctx)
	if err != nil {
		return fmt.Errorf("cluster overlays: %w", err)
	}
	otherOverlays := make([]swarm.Address, 0, len(clusterOverlays))
	for _, overlay := range clusterOverlays {
		if !overlay.Equal(addresses.Overlay) {
			otherOverlays = append(otherOverlays, overlay)
		}
	}

	batches := make([]string, 2)
	for i := range 2 {
		c.logger.Infof("gsoc: creating postage batch. duration=%s, depth=%d, label=%s", o.PostageTTL, o.PostageDepth, o.PostageLabel)
		batchID, err := uploadClient.GetOrCreateMutableBatch(ctx, o.PostageTTL, o.PostageDepth, o.PostageLabel)
		if err != nil {
			return err
		}
		c.logger.Infof("gsoc: postage batch created: %s", batchID)
		batches[i] = batchID
	}

	m := messenger{
		logger:          c.logger,
		uploadClient:    uploadClient,
		listenClient:    listenClient,
		listenerOverlay: addresses.Overlay,
		otherOverlays:   otherOverlays,
		batches:         batches,
		numChunks:       o.Chunks,
	}

	c.logger.Infof("gsoc: send messages to one resource id, each message after the previous one arrived...")
	if err := m.runSequential(ctx); err != nil {
		return fmt.Errorf("sequential: %w", err)
	}
	c.logger.Infof("gsoc: sequential part done")

	c.logger.Infof("gsoc: send messages in parallel, one resource id per message...")
	if err := m.runParallel(ctx); err != nil {
		return fmt.Errorf("parallel: %w", err)
	}
	c.logger.Infof("gsoc: parallel part done")

	return nil
}

// messenger uploads GSOC messages on one node and receives them on the
// listener.
type messenger struct {
	logger          logging.Logger
	uploadClient    *bee.Client
	listenClient    *bee.Client
	listenerOverlay swarm.Address
	otherOverlays   []swarm.Address // all cluster overlays except the listener
	batches         []string
	numChunks       int
}

// runSequential sends all messages to one SOC address and waits for each one
// before sending the next.
//
// Each upload replaces the content at that address, so a message replaced
// before the listener syncs it would never arrive.
func (m *messenger) runSequential(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sub, err := m.subscribe(ctx)
	if err != nil {
		return err
	}
	defer sub.close()

	for i := range m.numChunks {
		start := time.Now()
		if err := m.upload(ctx, sub, i); err != nil {
			return err
		}
		if err := waitForMessage(ctx, sub.messages, payload(i), messageTimeout); err != nil {
			return err
		}
		m.logger.Infof("gsoc: received message %s on node %s, %s after the upload started", payload(i), m.listenClient.Name(), time.Since(start).Round(time.Millisecond))
	}

	return nil
}

// runParallel sends all messages at once, each to its own SOC address.
//
// Messages sent at once to one SOC address replace each other on the nodes
// that store it, so the listener could miss some of them.
func (m *messenger) runParallel(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	subs := make([]subscription, 0, m.numChunks)
	defer func() {
		for _, sub := range subs {
			sub.close()
		}
	}()
	for range m.numChunks {
		sub, err := m.subscribe(ctx)
		if err != nil {
			return err
		}
		subs = append(subs, sub)
	}

	// Start all waiters before the first upload.
	var waiters sync.WaitGroup
	waitErrs := make([]error, len(subs))
	start := time.Now()
	for i, sub := range subs {
		waiters.Go(func() {
			waitErrs[i] = waitForMessage(ctx, sub.messages, payload(i), parallelTimeout)
			if waitErrs[i] == nil {
				m.logger.Infof("gsoc: received message %s on node %s, %s after the uploads started", payload(i), m.listenClient.Name(), time.Since(start).Round(time.Millisecond))
			}
		})
	}

	var uploads errgroup.Group
	for i, sub := range subs {
		uploads.Go(func() error {
			return m.upload(ctx, sub, i)
		})
	}
	uploadErr := uploads.Wait()
	if uploadErr != nil {
		cancel() // stop the waiters
	}
	waiters.Wait()

	if uploadErr != nil {
		return uploadErr
	}
	return errors.Join(waitErrs...)
}

// upload sends message i to the SOC address of sub, with batch i modulo the
// number of batches.
func (m *messenger) upload(ctx context.Context, sub subscription, i int) error {
	batchID := m.batches[i%len(m.batches)]
	m.logger.Infof("gsoc: submitting soc to node=%s, payload=%s, batch=%s", m.uploadClient.Name(), payload(i), batchID)
	return uploadSoc(ctx, m.uploadClient, payload(i), sub.resourceID, batchID, sub.privKey)
}

// payload returns the content of message i.
func payload(i int) string {
	return fmt.Sprintf("data %d", i)
}

// subscription holds a mined resource id, its owner key and the listener
// websocket for the resulting SOC address.
type subscription struct {
	privKey    *ecdsa.PrivateKey
	resourceID []byte
	messages   <-chan string
	close      func()
}

// subscribe mines a resource id close to the listener and opens the listener
// websocket for its SOC address.
func (m *messenger) subscribe(ctx context.Context) (subscription, error) {
	privKey, err := crypto.GenerateSecp256k1Key()
	if err != nil {
		return subscription{}, fmt.Errorf("generate key: %w", err)
	}

	m.logger.Infof("gsoc: mining resource id for overlay=%s, minimum proximity order=%d, other overlays=%d", m.listenerOverlay, minListenerPO, len(m.otherOverlays))
	miningCtx, cancel := context.WithTimeout(ctx, miningTimeout)
	defer cancel()
	start := time.Now()
	resourceID, socAddress, attempts, err := mineResourceID(miningCtx, m.listenerOverlay, m.otherOverlays, privKey, minListenerPO)
	if err != nil {
		return subscription{}, fmt.Errorf("mine resource id: %d attempts: %w", attempts, err)
	}
	m.logger.Infof("gsoc: socAddress=%s, listener node address=%s, node=%s, proximity order to listener=%d, highest proximity order to another overlay=%d, attempts=%d, duration=%s",
		socAddress, m.listenerOverlay, m.listenClient.Name(), swarm.Proximity(socAddress.Bytes(), m.listenerOverlay.Bytes()), highestProximity(socAddress, m.otherOverlays), attempts, time.Since(start))

	// Use ctx, not miningCtx: the websocket stays open after subscribe returns.
	messages, closer, err := wslistener.ListenWebSocket(ctx, m.listenClient, fmt.Sprintf("/gsoc/subscribe/%s", socAddress), m.logger)
	if err != nil {
		return subscription{}, fmt.Errorf("listen websocket: %w", err)
	}

	return subscription{
		privKey:    privKey,
		resourceID: resourceID,
		messages:   messages,
		close:      closer,
	}, nil
}

// errMessageNotReceived means the message timed out or the websocket closed.
var errMessageNotReceived = errors.New("message not received")

// waitForMessage reads messages until want arrives and skips any other
// message, such as a repeated delivery.
func waitForMessage(ctx context.Context, messages <-chan string, want string, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case got, ok := <-messages:
			if !ok {
				// The listener also closes the channel when ctx ends.
				if err := ctx.Err(); err != nil {
					return err
				}
				return fmt.Errorf("%w: %s: websocket closed", errMessageNotReceived, want)
			}
			if got == want {
				return nil
			}
		case <-timer.C:
			return fmt.Errorf("%w: %s: timeout after %s", errMessageNotReceived, want, timeout)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// mineResourceID finds a resource id whose SOC address has a proximity order
// of at least minPO to target and a lower one to every overlay in others, so
// no other node is closer to it than target. others must not contain target.
//
// It returns the resource id, the SOC address and the number of attempts, or
// the context error when ctx ends first.
func mineResourceID(ctx context.Context, target swarm.Address, others []swarm.Address, privKey *ecdsa.PrivateKey, minPO uint8) ([]byte, swarm.Address, uint64, error) {
	resourceID := make([]byte, 32)
	owner, err := crypto.NewEthereumAddress(privKey.PublicKey)
	if err != nil {
		return nil, swarm.ZeroAddress, 0, err
	}

	var attempts uint64
	for {
		select {
		case <-ctx.Done():
			return nil, swarm.ZeroAddress, attempts, ctx.Err()
		default:
		}

		binary.LittleEndian.PutUint64(resourceID, attempts)
		address, err := soc.CreateAddress(resourceID, owner)
		if err != nil {
			return nil, swarm.ZeroAddress, attempts, err
		}
		attempts++

		if isClosest(address, target, others, minPO) {
			return resourceID, address, attempts, nil
		}
	}
}

// isClosest reports whether address has a proximity order of at least minPO
// to target and a lower one to every overlay in others.
func isClosest(address, target swarm.Address, others []swarm.Address, minPO uint8) bool {
	po := swarm.Proximity(address.Bytes(), target.Bytes())
	if po < minPO {
		return false
	}
	for _, o := range others {
		if swarm.Proximity(address.Bytes(), o.Bytes()) >= po {
			return false
		}
	}
	return true
}

// highestProximity returns the highest proximity order of address to any
// overlay.
func highestProximity(address swarm.Address, overlays []swarm.Address) uint8 {
	var highest uint8
	for _, o := range overlays {
		highest = max(highest, swarm.Proximity(address.Bytes(), o.Bytes()))
	}
	return highest
}

type socData struct {
	Owner string
	Sig   string
	Data  []byte
}

func uploadSoc(ctx context.Context, client *bee.Client, msg string, resourceID []byte, batchID string, privKey *ecdsa.PrivateKey) error {
	d, err := makeSoc(msg, resourceID, privKey)
	if err != nil {
		return fmt.Errorf("make soc: %w", err)
	}

	_, err = client.UploadSOC(ctx, d.Owner, hex.EncodeToString(resourceID), d.Sig, d.Data, batchID)
	if err != nil {
		return fmt.Errorf("upload soc: %w", err)
	}

	return nil
}

func makeSoc(msg string, id []byte, privKey *ecdsa.PrivateKey) (*socData, error) {
	signer := crypto.NewDefaultSigner(privKey)

	ch, err := cac.New([]byte(msg))
	if err != nil {
		return nil, err
	}

	sch, err := soc.New(id, ch).Sign(signer)
	if err != nil {
		return nil, err
	}

	chunkData := sch.Data()
	signatureBytes := chunkData[swarm.HashSize : swarm.HashSize+swarm.SocSignatureSize]

	publicKey, err := signer.PublicKey()
	if err != nil {
		return nil, err
	}

	ownerBytes, err := crypto.NewEthereumAddress(*publicKey)
	if err != nil {
		return nil, err
	}

	return &socData{
		Owner: hex.EncodeToString(ownerBytes),
		Sig:   hex.EncodeToString(signatureBytes),
		Data:  ch.Data(),
	}, nil
}
