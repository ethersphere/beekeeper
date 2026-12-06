package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"time"

	"github.com/ethersphere/bee/v2/pkg/cac"
	"github.com/ethersphere/bee/v2/pkg/crypto"
	"github.com/ethersphere/bee/v2/pkg/swarm"
	"github.com/ethersphere/beekeeper/pkg/bee"
	"github.com/ethersphere/beekeeper/pkg/bee/api"
	"github.com/ethersphere/beekeeper/pkg/beekeeper"
	"github.com/ethersphere/beekeeper/pkg/logging"
	"github.com/ethersphere/beekeeper/pkg/orchestration"
	"github.com/ethersphere/beekeeper/pkg/random"
)

// Options represents check options
type Options struct {
	FilesInCollection int
	GasPrice          string
	MaxPathnameLength int32
	PostageTTL        time.Duration
	PostageDepth      uint64
	PostageLabel      string
	Seed              int64
}

// NewDefaultOptions returns new default options
func NewDefaultOptions() Options {
	return Options{
		FilesInCollection: 10,
		GasPrice:          "",
		MaxPathnameLength: 64,
		PostageTTL:        24 * time.Hour,
		PostageDepth:      16,
		PostageLabel:      "test-label",
		Seed:              0,
	}
}

const (
	// downloadRetryInterval is the wait before each download attempt.
	downloadRetryInterval = 5 * time.Second
	// downloadRetries is the number of download attempts (50 seconds).
	downloadRetries = 10
	// feedUpdateDownloadRetries is the number of download attempts after a
	// feed update (90 seconds).
	//
	// The download node reads the feed before the update exists. That read also
	// asks the peers of the download node for the chunk of the next feed index,
	// which does not exist yet, so every asked peer answers that it does not
	// have the chunk. The retrieval of the download node then skips each of
	// these peers for that chunk for one minute after its answer. One retrieval
	// asks up to 32 peers (34 when it reaches the neighborhood of the chunk),
	// so on a network where the download node has fewer connected peers than
	// that, every peer can be skipped. The download node then answers "not
	// found" without asking any peer until the minute has passed, also after
	// the update was uploaded. 90 seconds of attempts cover that minute; the
	// check logs the time until the update is readable.
	feedUpdateDownloadRetries = 18
)

// compile check whether Check implements interface
var _ beekeeper.Action = (*CheckV2)(nil)

// Check instance.
type CheckV2 struct {
	logger logging.Logger
}

// NewCheck returns a new check instance.
func NewCheck(logger logging.Logger) beekeeper.Action {
	return &CheckV2{
		logger: logger,
	}
}

func (c *CheckV2) Run(ctx context.Context, cluster orchestration.Cluster, opts any) (err error) {
	o, ok := opts.(Options)
	if !ok {
		return fmt.Errorf("invalid options type")
	}

	rnd := random.PseudoGenerator(o.Seed)
	clients, err := cluster.ShuffledFullNodeClients(ctx, rnd)
	if err != nil {
		return fmt.Errorf("node clients shuffle: %w", err)
	}

	if len(clients) < 2 {
		return fmt.Errorf("not enough nodes to run manifest check")
	}
	upClient := clients[0]
	downClient := clients[1]

	err = c.checkWithoutSubDirs(ctx, rnd, o, upClient, downClient)
	if err != nil {
		return fmt.Errorf("check without subdirs: %w", err)
	}

	err = c.checkWithSubDirs(ctx, rnd, o, upClient, downClient)
	if err != nil {
		return fmt.Errorf("check with subdirs: %w", err)
	}

	return nil
}

func (c *CheckV2) checkWithoutSubDirs(ctx context.Context, rnd *rand.Rand, o Options, upClient *bee.Client, downClient *bee.Client) error {
	files, err := generateFiles(rnd, o.FilesInCollection, o.MaxPathnameLength)
	if err != nil {
		return fmt.Errorf("generate files: %w", err)
	}

	tarReader, err := tarFiles(files)
	if err != nil {
		return fmt.Errorf("tar files: %w", err)
	}

	tarFile := bee.NewBufferFile("", tarReader)
	batchID, err := upClient.GetOrCreateMutableBatch(ctx, o.PostageTTL, o.PostageDepth, o.PostageLabel)
	if err != nil {
		return fmt.Errorf("node %s: batch id %w", upClient.Name(), err)
	}
	c.logger.Infof("node %s: batch id %s", upClient.Name(), batchID)

	if err := upClient.UploadCollection(ctx, &tarFile, api.UploadOptions{BatchID: batchID}); err != nil {
		return fmt.Errorf("node %d: %w", 0, err)
	}

	for _, file := range files {
		if err := c.downloadAndVerify(ctx, downClient, tarFile.Address(), &file, bee.File{}, downloadRetries); err != nil {
			return fmt.Errorf("download and verify file: %w", err)
		}
	}
	return nil
}

func (c *CheckV2) checkWithSubDirs(ctx context.Context, rnd *rand.Rand, o Options, upClient *bee.Client, downClient *bee.Client) error {
	privKey, err := crypto.GenerateSecp256k1Key()
	if err != nil {
		return fmt.Errorf("generate private key: %w", err)
	}

	signer := crypto.NewDefaultSigner(privKey)
	topic, err := crypto.LegacyKeccak256([]byte("my-website-v2"))
	if err != nil {
		return fmt.Errorf("topic: %w", err)
	}

	batchID, err := upClient.GetOrCreateMutableBatch(ctx, o.PostageTTL, o.PostageDepth, o.PostageLabel)
	if err != nil {
		return fmt.Errorf("node %s: batch id %w", upClient.Name(), err)
	}
	c.logger.Infof("node %s: batch id %s", upClient.Name(), batchID)

	rootFeedRef, err := upClient.CreateRootFeedManifest(ctx, signer, topic, api.UploadOptions{BatchID: batchID})
	if err != nil {
		return fmt.Errorf("create root feed manifest: %w", err)
	}
	c.logger.Infof("root feed reference: %s", rootFeedRef.Reference)

	time.Sleep(3 * time.Second)

	paths := []string{"index.html", "assets/styles/styles.css", "assets/styles/images/image.png", "error.html"}
	files, err := generateFilesWithPaths(rnd, paths, int(o.MaxPathnameLength))
	if err != nil {
		return fmt.Errorf("generate files with paths: %w", err)
	}

	tarReader, err := tarFiles(files)
	if err != nil {
		return fmt.Errorf("tar initial files: %w", err)
	}

	tarFile := bee.NewBufferFile("", tarReader)
	if err := upClient.UploadCollection(ctx, &tarFile, api.UploadOptions{BatchID: batchID, IndexDocument: "index.html"}); err != nil {
		return fmt.Errorf("upload initial collection: %w", err)
	}
	c.logger.Infof("collection uploaded: %s", tarFile.Address())

	time.Sleep(3 * time.Second)

	rChData, err := upClient.DownloadChunk(ctx, tarFile.Address(), "", nil)
	if err != nil {
		return fmt.Errorf("download chunk: %w", err)
	}

	// make chunk from byte array rChData
	rCh, err := cac.NewWithDataSpan(rChData)
	if err != nil {
		return fmt.Errorf("create chunk from data: %w", err)
	}
	c.logger.Infof("rChData downloaded: chunk data %v bytes", len(rChData))

	// push first version of website to the feed
	ref, err := upClient.UpdateFeedWithRootChunk(ctx, signer, topic, 0, rCh, api.UploadOptions{BatchID: batchID})
	if err != nil {
		return fmt.Errorf("update feed with root chunk: %w", err)
	}
	c.logger.Infof("feed updated: %s", ref.Reference)

	// download root (index.html) from the feed
	err = c.downloadAndVerify(ctx, downClient, rootFeedRef.Reference, nil, files[0], downloadRetries)
	if err != nil {
		return fmt.Errorf("download and verify initial index document: %w", err)
	}

	// update  website files
	files, err = generateFilesWithPaths(rnd, paths, int(o.MaxPathnameLength))
	if err != nil {
		return fmt.Errorf("generate files with paths: %w", err)
	}

	tarReader, err = tarFiles(files)
	if err != nil {
		return fmt.Errorf("tar updated files: %w", err)
	}

	tarFile = bee.NewBufferFile("", tarReader)
	if err := upClient.UploadCollection(ctx, &tarFile, api.UploadOptions{BatchID: batchID, IndexDocument: "index.html"}); err != nil {
		return err
	}
	c.logger.Infof("collection uploaded: %s", tarFile.Address())

	time.Sleep(3 * time.Second)

	// Download Root Chunk of the new collection
	rChData, err = upClient.DownloadChunk(ctx, tarFile.Address(), "", nil)
	if err != nil {
		return err
	}

	rCh, err = cac.NewWithDataSpan(rChData)
	if err != nil {
		return fmt.Errorf("create chunk from data: %w", err)
	}
	c.logger.Infof("feed root chunk downloaded: %d bytes", len(rChData))

	// push 2nd version of website to the feed
	ref, err = upClient.UpdateFeedWithRootChunk(ctx, signer, topic, 1, rCh, api.UploadOptions{BatchID: batchID})
	if err != nil {
		return fmt.Errorf("update feed with root chunk: %w", err)
	}
	updatedAt := time.Now()
	c.logger.Infof("feed updated: %s", ref.Reference)

	// download updated index.html from the feed, see feedUpdateDownloadRetries
	err = c.downloadAndVerify(ctx, downClient, rootFeedRef.Reference, nil, files[0], feedUpdateDownloadRetries)
	if err != nil {
		return fmt.Errorf("download and verify updated index document: %.0f seconds after the feed update: %w", time.Since(updatedAt).Seconds(), err)
	}
	c.logger.Infof("node %s: feed update readable %.0f seconds after the feed update", downClient.Name(), time.Since(updatedAt).Seconds())

	// download other paths and compare
	for i := 0; i < len(files); i++ {
		err = c.downloadAndVerify(ctx, downClient, tarFile.Address(), &files[i], files[0], downloadRetries)
		if err != nil {
			return fmt.Errorf("download and verify file: %w", err)
		}
	}

	return nil
}

// downloadAndVerify retrieves a file from the given address using the specified client.
// If the file parameter is nil, it downloads the index file in the collection.
// Then it verifies the hash of the downloaded file against the expected hash.
// It makes up to retries attempts, each after downloadRetryInterval.
func (c *CheckV2) downloadAndVerify(ctx context.Context, client *bee.Client, address swarm.Address, file *bee.File, indexFile bee.File, retries int) error {
	expectedHash := indexFile.Hash()
	fName := ""
	if file != nil {
		fName = file.Name()
		expectedHash = file.Hash()
	}
	c.logger.Infof("downloading file: %s/%s", address, fName)

	for range retries {
		select {
		case <-time.After(downloadRetryInterval):
			_, hash, err := client.DownloadManifestFile(ctx, address, fName)
			if err != nil {
				c.logger.Infof("node %s: error retrieving file: %s", client.Name(), err.Error())
				continue
			}

			c.logger.Infof("want hash: %s, got hash: %s", hex.EncodeToString(expectedHash), hex.EncodeToString(hash))
			if !bytes.Equal(expectedHash, hash) {
				c.logger.Infof("node %s: file hash does not match.", client.Name())
				continue
			}
			c.logger.Infof("node %s: file retrieved successfully", client.Name())
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return fmt.Errorf("failed getting manifest file '%s' after too many retries", fName)
}

func generateFilesWithPaths(r *rand.Rand, paths []string, maxSize int) ([]bee.File, error) {
	files := make([]bee.File, len(paths))
	for i, path := range paths {
		size := int64(r.Intn(maxSize)) + 1
		file := bee.NewRandomFile(r, path, size)
		err := file.CalculateHash()
		if err != nil {
			return nil, err
		}
		files[i] = file
	}
	return files, nil
}

func generateFiles(r *rand.Rand, filesCount int, maxPathnameLength int32) ([]bee.File, error) {
	files := make([]bee.File, filesCount)

	for i := range filesCount {
		pathnameLength := int64(r.Int31n(maxPathnameLength-1)) + 1 // ensure path with length of at least one

		b := make([]byte, pathnameLength)

		_, err := r.Read(b)
		if err != nil {
			return nil, err
		}

		pathname := hex.EncodeToString(b)

		file := bee.NewRandomFile(r, pathname, pathnameLength)

		err = file.CalculateHash()
		if err != nil {
			return nil, err
		}

		files[i] = file
	}

	return files, nil
}

// tarFiles receives an array of files and creates a new tar archive with those
// files as a collection.
func tarFiles(files []bee.File) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	defer tw.Close()

	for _, file := range files {
		// create tar header and write it
		hdr := &tar.Header{
			Name: file.Name(),
			Mode: 0o600,
			Size: file.Size(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}

		b, err := io.ReadAll(file.DataReader())
		if err != nil {
			return nil, err
		}

		// write the file data to the tar
		if _, err := tw.Write(b); err != nil {
			return nil, err
		}
	}

	return &buf, nil
}
