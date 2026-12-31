// Package offsite publishes backup generations in a directory, S3 or SSH store.
package offsite

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/folbricht/desync"
	"github.com/google/uuid"
	"golang.org/x/crypto/chacha20poly1305"

	"srv/internal/model"
	"srv/internal/transfer"
)

var ErrUnlock = errors.New("backup store lock release failed")

// ErrPublishUnknown means a live manifest write was attempted but could not
// be confirmed. Reconcile the returned Info.ID before starting another capture.
var ErrPublishUnknown = errors.New("backup manifest publication unconfirmed")

type Store struct {
	objects
	storeID    string
	converters desync.Converters
	seal       cipher.AEAD
	dump       []string
}

func (s *Store) Remote() bool {
	_, local := s.objects.(*directoryObjects)
	return !local
}

type Info struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	InstanceID    string    `json:"instance_id"`
	SeriesID      string    `json:"series_id,omitempty"`
	PolicyHash    string    `json:"policy_hash,omitempty"`
	Slot          int64     `json:"slot,omitempty"`
	SourceBytes   int64     `json:"source_bytes"`
	Fallback      string    `json:"fallback,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	SizeBytes     int64     `json:"size_bytes"`
	UploadedBytes int64     `json:"uploaded_bytes"`
}

func (i Info) Series() string {
	if i.SeriesID != "" {
		return i.SeriesID
	}
	return i.InstanceID
}

type CreateOptions struct {
	JobID                string
	SeriesID, PolicyHash string
	Slot                 int64
	Incremental          bool
	ImageMode            string
	Live                 *LivePublication   `json:"-"`
	CheckPolicy          func() error       `json:"-"`
	CheckStore           func(string) error `json:"-"`
}

// LivePublication requires CapturedAt, BeforePublish and a pinned store.
// All callbacks run under the store lock. Slot replays skip them.
type LivePublication struct {
	BeforeDump     func() error
	CapturedAt     func() time.Time
	FullScanReason string // set when the whole capture must bypass delta negotiation
	// Record persists the digest of the final (possibly encrypted) envelope
	// before the last owner and policy checks.
	Record        func(Info, string) error
	BeforePublish func(context.Context, Info) error
	// Confirmed receives guest disk index hashes keyed by manifest disk name.
	Confirmed func(time.Time, map[string]string)
	uncertain []byte // exact envelope for one read-only reconciliation
}

type manifest struct {
	Info
	Version int             `json:"version"`
	VM      json.RawMessage `json:"vm"`
	Disks   map[string]disk `json:"disks"`
}

type disk struct {
	Size        int64    `json:"size"`
	IndexHash   string   `json:"index_sha256,omitempty"`
	Parts       []string `json:"parts,omitempty"`
	Hash        string   `json:"sha256,omitempty"`
	BlockDigest string   `json:"block_digest,omitempty"`
	FullReadAt  int64    `json:"full_read_at,omitempty"`
}

const diskPattern = `(rootfs|dump|volume-` + model.VolumeIDPattern + `)`

var diskID = regexp.MustCompile(`^` + diskPattern + `$`)

func validImageMode(mode string) bool {
	return mode == "" || mode == "full" || mode == "delta"
}

// Only initialized destinations have a stable namespace for local parents.
func (c Config) CaptureOptions() CreateOptions {
	opts := CreateOptions{Incremental: c.StoreID != "", ImageMode: c.ImageMode}
	if c.Incremental != nil {
		opts.Incremental = *c.Incremental
	}
	if opts.ImageMode == "" {
		opts.ImageMode = "full"
		if c.StoreID != "" {
			opts.ImageMode = "delta"
		}
	}
	return opts
}

func Open(c Config) (*Store, error) {
	// A pinned archive must already exist. Never create a local directory
	// in place of a missing shared mount, even for a scheduled writer.
	return openStore(c, c.StoreID == "")
}

func openStore(c Config, createDirectory bool) (*Store, error) {
	if len(c.DumpCommand) > 0 && !filepath.IsAbs(c.DumpCommand[0]) {
		return nil, errors.New("dump_command requires an absolute executable path")
	}
	if !validImageMode(c.ImageMode) {
		return nil, errors.New("expected image_mode full or delta")
	}
	if (c.StoreID != "" || c.CaptureOptions().Incremental || c.ImageMode == "delta") && !validGenerationID(c.StoreID) {
		return nil, errors.New("expected store_id UUID for managed backup store")
	}
	s := &Store{converters: desync.Converters{desync.Compressor{}}, dump: c.DumpCommand, storeID: c.StoreID}
	if c.EncryptionKey != "" {
		key, err := base64.StdEncoding.DecodeString(c.EncryptionKey)
		if err != nil || len(key) != 32 {
			return nil, errors.New("encryption_key must encode 32 bytes in base64")
		}
		enc, err := desync.NewXChaCha20Poly1305(key)
		if err != nil {
			return nil, err
		}
		s.converters = append(s.converters, enc)
		s.seal, err = chacha20poly1305.NewX(key)
		if err != nil {
			return nil, err
		}
	} else if c.Bucket != "" {
		return nil, errors.New("S3 backup stores require encryption_key")
	}
	var err error
	s.objects, err = openStoreObjects(c, createDirectory)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Pin the retention domain as well as the encryption format. In particular,
// backup vacuum must never collect the only copy of an evicted cold disk.
func (s *Store) locked(ctx context.Context, create bool, fn func() error) (err error) {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if e := unlock(); e != nil {
			err = errors.Join(err, ErrUnlock, e)
		}
	}()
	if err := s.checkMarkers(ctx, create); err != nil {
		return err
	}
	return fn()
}

func (s *Store) checkMarkers(ctx context.Context, create bool) error {
	const key = "srv-store-v1"
	b, err := s.Get(ctx, key, 256)
	if errors.Is(err, fs.ErrNotExist) && create && s.storeID == "" {
		keys, e := s.objects.List(ctx, "")
		if e != nil {
			return e
		}
		if len(keys) > 0 {
			return errors.New("expected empty backup namespace")
		}
		if err = s.Put(ctx, key, s.encode(key, []byte(key))); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if plain, e := s.decode(key, b); e != nil || string(plain) != key {
		return errors.New("backup store kind, format or encryption key mismatch")
	}
	if s.storeID != "" {
		if id, err := s.identity(ctx); err != nil || id != s.storeID {
			return errors.New("backup store identity mismatch")
		}
	}
	return ctx.Err()
}

func (s *Store) encode(key string, b []byte) []byte {
	if s.seal == nil {
		return b
	}
	nonce := make([]byte, s.seal.NonceSize())
	rand.Read(nonce)
	return s.seal.Seal(nonce, nonce, b, []byte(key))
}

func (s *Store) decode(key string, b []byte) ([]byte, error) {
	if s.seal == nil {
		return b, nil
	}
	n := s.seal.NonceSize()
	if len(b) < n {
		return nil, io.ErrUnexpectedEOF
	}
	return s.seal.Open(nil, b[:n], b[n:], []byte(key))
}

func manifestKey(id string) string { return "manifests/" + id + ".json" }
func indexKey(id, d string) string { return "indexes/" + id + "/" + d + ".caibx" }

func validGenerationID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

func (s *Store) manifestIDs(ctx context.Context) ([]string, error) {
	keys, err := s.objects.List(ctx, "manifests/")
	if err != nil {
		return nil, err
	}
	for i, k := range keys {
		id := strings.TrimSuffix(strings.TrimPrefix(k, "manifests/"), ".json")
		if k != manifestKey(id) || !validGenerationID(id) {
			return nil, fmt.Errorf("unexpected manifest %q", k)
		}
		keys[i] = id
	}
	// Overlapping listing pages must never make a generation its own replacement.
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

// Only the manifest makes a generation visible. Never publish a manifest
// that exceeds the corresponding reader's limit after encryption.
func (s *Store) publishManifest(ctx context.Context, m manifest, live *LivePublication) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	k := manifestKey(m.ID)
	data := s.encode(k, b)
	if len(data) > maxVMManifest {
		return errors.New("oversize backup manifest")
	}
	if live != nil {
		if err := s.checkMarkers(ctx, false); err != nil {
			return err
		}
		if live.Record != nil {
			if err := live.Record(m.Info, fmt.Sprintf("%x", sha256.Sum256(data))); err != nil {
				return err
			}
		}
		if err := live.BeforePublish(ctx, m.Info); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	putErr := s.Put(ctx, k, data)
	if putErr != nil && live == nil {
		return putErr
	}
	err = s.confirmManifest(ctx, k, data, putErr != nil)
	if err != nil && live != nil {
		live.uncertain = data
		return errors.Join(ErrPublishUnknown, putErr, err)
	}
	return err
}

// A lost PUT response can also mean rename succeeded but the directory
// sync failed. Under the store lock, fence the visible bytes without ever
// resending them. SSH sync covers the filesystem even on a fresh session.
func (s *Store) confirmManifest(ctx context.Context, key string, data []byte, uncertain bool) error {
	got, err := s.Get(ctx, key, maxVMManifest)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, data) {
		return errors.New("backup manifest readback mismatch")
	}
	if uncertain {
		return s.syncFiles()
	}
	return nil
}

// Validate the restore inventory before publication and before vacuum can
// treat this generation as a replacement. A dump is not a VM disk.
func (m manifest) validateSource() (string, error) {
	var source struct {
		Instance struct {
			ID, Name        string
			RootFSSizeBytes int64 `json:"rootfs_size_bytes"`
		}
		Volumes []struct {
			ID        string
			SizeBytes int64 `json:"size_bytes"`
		}
	}
	if err := json.Unmarshal(m.VM, &source); err != nil {
		return "", err
	}
	id, err := uuid.Parse(source.Instance.ID)
	if err != nil || id == uuid.Nil || source.Instance.Name != m.Name || m.Name == "" {
		return "", errors.New("invalid source VM identity")
	}
	expected := model.DiskInventory{"rootfs": source.Instance.RootFSSizeBytes}
	for _, v := range source.Volumes {
		if err := expected.AddVolume(v.ID, v.SizeBytes); err != nil {
			return "", err
		}
	}
	remaining := m.SizeBytes
	for key, d := range m.Disks {
		if d.Size <= 0 || d.Size > remaining || key != "dump" && expected[key] != d.Size {
			return "", fmt.Errorf("unexpected or mismatched backup disk %q", key)
		}
		remaining -= d.Size
		delete(expected, key)
	}
	if len(expected) != 0 || remaining != 0 {
		return "", errors.New("incomplete backup or incorrect total size")
	}
	return id.String(), nil
}

// Reserve the portable VM metadata (1 MiB), envelope including encryption,
// and a conservative allowance per disk for its key, size and checksums.
// The remaining space covers over 14 TiB of images and dumps in aggregate.
const maxVMManifest = 64 << 20
const vmDiskBudget = maxVMManifest - (1 << 20) - 4096
const diskEntryBytes = 256
const partEntryBytes = 67 // quoted SHA-256 hex digest and separator

func (s *Store) read(ctx context.Context, id string) (m manifest, err error) {
	if !validGenerationID(id) {
		return m, errors.New("invalid backup id")
	}
	k := manifestKey(id)
	data, err := s.Get(ctx, k, maxVMManifest)
	if err != nil {
		return m, err
	}
	return s.parseManifest(id, data)
}

func (s *Store) parseManifest(id string, data []byte) (m manifest, err error) {
	k := manifestKey(id)
	b, err := s.decode(k, data)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	source, err := m.validateSource()
	if err != nil || source != m.InstanceID || m.ID != id || m.CreatedAt.IsZero() ||
		(m.Version != 1 && m.Version != 2) || !validGenerationID(m.Series()) || m.Slot < 0 ||
		(m.Slot > 0 || m.Version == 2) && m.SeriesID == "" {
		return m, errors.New("invalid backup manifest")
	}
	for key, d := range m.Disks {
		switch {
		case d.BlockDigest != "" || d.FullReadAt != 0:
			if m.Version != 2 || key == "dump" || d.Hash != "" || len(d.Parts) != 0 || d.FullReadAt <= 0 ||
				!digestPattern.MatchString(d.BlockDigest) || !digestPattern.MatchString(d.IndexHash) {
				return m, errors.New("invalid incremental disk metadata")
			}
		case len(d.Parts) > 0:
			if err := d.validateParts(); err != nil {
				return m, err
			}
		case key == "dump" || !digestPattern.MatchString(d.Hash) || !digestPattern.MatchString(d.IndexHash):
			return m, errors.New("invalid native disk metadata")
		}
	}
	return m, nil
}

type SaveDisk = func(id string, size int64, stream Stream) error

// runProducer owns the process group through stdout draining. CommandContext
// alone stops watching when the shell exits, even if its children hold the pipe.
func runProducer(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Drain stdout ourselves. WaitDelay also counts time blocked writing the
	// last bytes to a slow store after a successful producer has exited.
	dst := cmd.Stdout
	if dst == nil {
		dst = io.Discard
	}
	cmd.Stdout = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	kill := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		kill()
		stdout.Close()
		close(done)
	})
	_, copyErr := io.Copy(dst, producerReader{stdout})
	if copyErr != nil {
		kill()
	}
	// A hook can close stdout and then stall. Start the exit deadline only
	// after all writes to the consumer have completed.
	expired := make(chan struct{})
	timer := time.AfterFunc(5*time.Second, func() { kill(); close(expired) })
	err = cmd.Wait()
	if !timer.Stop() {
		<-expired
		err = errors.Join(context.DeadlineExceeded, err)
	}
	if !stop() {
		<-done
	} else if err != nil {
		kill()
	}
	return errors.Join(copyErr, err, ctx.Err())
}

func (s *Store) Create(ctx context.Context, name string, capture func(SaveDisk) (json.RawMessage, error)) (Info, error) {
	return s.CreateSeries(ctx, name, CreateOptions{}, func(save SaveDisk, _ *DeltaWriter) (json.RawMessage, error) { return capture(save) })
}

func (s *Store) CreateSeries(ctx context.Context, name string, opts CreateOptions, capture func(SaveDisk, *DeltaWriter) (json.RawMessage, error)) (Info, error) {
	if opts.Live != nil {
		return Info{}, errors.New("live publication requires CreateHASeries")
	}
	return s.createSeries(ctx, name, opts, func(_ Info, save SaveDisk, delta *DeltaWriter) (json.RawMessage, error) {
		return capture(save, delta)
	})
}

// CreateFullSeries binds an external capture to the actual store and the
// newly allocated manifest. Slot replays never enter capture.
func (s *Store) CreateFullSeries(ctx context.Context, name, storeID string, opts CreateOptions, capture func(Info, SaveDisk) (json.RawMessage, error)) (Info, error) {
	opts.Incremental = false
	return s.CreateHASeries(ctx, name, storeID, opts, func(info Info, save SaveDisk, _ *DeltaWriter) (json.RawMessage, error) {
		return capture(info, save)
	})
}

// CreateHASeries preflights the latest generation under the slot lock. HA
// uses the block tracking switch, never the file image mode.
func (s *Store) CreateHASeries(ctx context.Context, name, storeID string, opts CreateOptions, capture func(Info, SaveDisk, *DeltaWriter) (json.RawMessage, error)) (Info, error) {
	if storeID != s.storeID {
		return Info{}, errors.New("backup store identity mismatch")
	}
	if opts.Live != nil {
		live := *opts.Live
		if storeID == "" || live.BeforePublish == nil || live.CapturedAt == nil {
			return Info{}, errors.New("live publication requires store identity and both callbacks")
		}
		if opts.CheckPolicy != nil {
			check := live.BeforePublish
			live.BeforePublish = func(ctx context.Context, i Info) error {
				if err := check(ctx, i); err != nil {
					return err
				}
				return opts.CheckPolicy()
			}
		}
		opts.Live = &live
	}
	opts.ImageMode = "full"
	return s.createSeries(ctx, name, opts, capture)
}

func (s *Store) createSeries(ctx context.Context, name string, opts CreateOptions, capture func(Info, SaveDisk, *DeltaWriter) (json.RawMessage, error)) (Info, error) {
	if !validImageMode(opts.ImageMode) || opts.ImageMode == "delta" && s.storeID == "" {
		return Info{}, errors.New("invalid image_mode or missing store_id")
	}
	incremental := opts.Incremental || opts.ImageMode == "delta"
	if opts.Slot < 0 || (opts.Slot > 0 || incremental || opts.SeriesID != "") && !validGenerationID(opts.SeriesID) {
		return Info{}, errors.New("invalid backup series or slot")
	}
	var committed manifest
	confirmed := func() {
		at := time.Now().UTC()
		if opts.Live.Confirmed != nil {
			hashes := make(map[string]string, len(committed.Disks))
			for key, d := range committed.Disks {
				if key != "dump" {
					hashes[key] = d.IndexHash
				}
			}
			opts.Live.Confirmed(at, hashes)
		}
		if transfer.QEMUHAProbe {
			fmt.Printf("HA-PUBLISHED %s since_cut_us=%d stream=%d uploaded=%d\n", committed.ID, at.Sub(committed.CreatedAt).Microseconds(), committed.SourceBytes, committed.UploadedBytes)
		}
	}
	err := s.locked(ctx, true, func() error {
		if opts.CheckStore != nil {
			id := s.storeID
			if id == "" {
				// An unpinned alias can still point at a managed HA store.
				var err error
				id, err = s.identity(ctx)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			if err := opts.CheckStore(id); err != nil {
				return err
			}
		}
		var latest *manifest
		if opts.Slot > 0 || incremental {
			all, err := s.inventory(ctx)
			if err != nil {
				return err
			}
			history := bySeries(all)[opts.SeriesID]
			if opts.Slot > 0 {
				committed.Info, err = s.publishedSlotLocked(ctx, history, opts.Slot, opts.PolicyHash)
				if err != nil || committed.ID != "" {
					return err
				}
			}
			if incremental && len(history) > 0 {
				latest = history[0]
			}
		}
		if opts.Live != nil && opts.Live.BeforeDump != nil {
			if err := opts.Live.BeforeDump(); err != nil {
				return err
			}
		}
		m := manifest{
			Version: 1, Disks: make(map[string]disk),
			Info: Info{
				ID: uuid.NewString(), Name: name, CreatedAt: time.Now().UTC(),
				SeriesID: opts.SeriesID, PolicyHash: opts.PolicyHash, Slot: opts.Slot,
			},
		}
		writer := s.newDeltaWriter(ctx, &m, latest)
		writer.imageMode = opts.ImageMode
		if opts.Live != nil {
			writer.capturedAt = opts.Live.CapturedAt
			if opts.Live.FullScanReason != "" {
				writer.fallback("ha", opts.Live.FullScanReason)
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var delta *DeltaWriter
		if incremental {
			m.Version = 2
			delta = writer
		}
		save := func(id string, size int64, stream Stream) error {
			if err := writer.save(id, size, stream); err != nil {
				return fmt.Errorf("save %s: %w", id, err)
			}
			return nil
		}
		if len(s.dump) > 0 {
			if err := save("dump", -1, func(ctx context.Context, w io.Writer) error {
				cmd := exec.Command(s.dump[0], s.dump[1:]...)
				cmd.Env = append(os.Environ(), "SRV_BACKUP_VM="+name)
				cmd.Stdout = transfer.Writer(ctx, w, transfer.Read, "")
				return runProducer(ctx, cmd)
			}); err != nil {
				return err
			}
		}
		var err error
		m.VM, err = capture(m.Info, save, delta)
		if err != nil {
			return err
		}
		if opts.Live != nil {
			m.CreatedAt = opts.Live.CapturedAt().UTC()
			if m.CreatedAt.Unix() <= 0 || m.CreatedAt.After(time.Now()) || !writer.cut.IsZero() && !writer.cut.Equal(m.CreatedAt) {
				return errors.New("invalid live capture time")
			}
		}
		if err := writer.finish(); err != nil {
			return err
		}
		m.InstanceID, err = m.validateSource()
		if err != nil {
			return err
		}
		if err := s.syncFiles(); err != nil {
			return err
		}
		if err := s.checkPresence(ctx, m); err != nil {
			return err
		}
		if opts.CheckPolicy != nil && opts.Live == nil {
			if err := opts.CheckPolicy(); err != nil {
				return err
			}
		}
		err = s.publishManifest(ctx, m, opts.Live)
		if err == nil || errors.Is(err, ErrPublishUnknown) {
			committed = m
		}
		if err == nil && opts.Live != nil {
			confirmed()
		}
		return err
	})
	// A broken SSH session loses both the response and its lock. Only a
	// fresh lock on the same store can confirm the write. Never resend it.
	if _, ssh := s.objects.(*sshObjects); ssh && errors.Is(err, ErrPublishUnknown) && ctx.Err() == nil {
		reconciled := false
		checkErr := s.locked(ctx, false, func() error {
			if err := s.confirmManifest(ctx, manifestKey(committed.ID), opts.Live.uncertain, true); err != nil {
				return err
			}
			// The previous presence check expired with the old lock.
			if err := s.checkPresence(ctx, committed); err != nil {
				return err
			}
			reconciled = true
			confirmed()
			return nil
		})
		if reconciled {
			return committed.Info, checkErr
		}
		err = errors.Join(err, checkErr)
	}
	return committed.Info, err
}

func (s *Store) inventory(ctx context.Context) ([]manifest, error) {
	ids, err := s.manifestIDs(ctx)
	if err != nil {
		return nil, err
	}
	var out []manifest
	for _, id := range ids {
		m, err := s.read(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b manifest) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (s *Store) List(ctx context.Context, name string) ([]Info, error) {
	out := []Info{}
	err := s.locked(ctx, false, func() error {
		all, err := s.inventory(ctx)
		if err != nil {
			return err
		}
		for _, m := range all {
			if name == "" || m.Name == name {
				out = append(out, m.Info)
			}
		}
		return nil
	})
	return out, err
}

func (s *Store) Restore(ctx context.Context, id string, restore func(json.RawMessage, func(string, int64, io.Writer) error) error) error {
	return s.locked(ctx, false, func() error {
		m, err := s.read(ctx, id)
		if err != nil {
			return err
		}
		return restore(m.VM, func(key string, size int64, w io.Writer) error {
			d, ok := m.Disks[key]
			if !ok || d.Size != size {
				return fmt.Errorf("missing or mismatched disk %q", key)
			}
			return s.extract(ctx, m, key, w)
		})
	})
}

func (s *Store) ExtractDump(ctx context.Context, id string, w io.Writer) error {
	return s.locked(ctx, false, func() error {
		m, err := s.read(ctx, id)
		if err != nil {
			return err
		}
		if _, ok := m.Disks["dump"]; !ok {
			return errors.New("backup contains no dump")
		}
		return s.extract(ctx, m, "dump", w)
	})
}

func (s *Store) Verify(ctx context.Context, id string, validate func(json.RawMessage) error) error {
	return s.check(ctx, id, false, validate)
}

func (s *Store) RestoreTest(ctx context.Context, id string, validate func(json.RawMessage) error) error {
	return s.check(ctx, id, true, validate)
}

func (s *Store) verifyDisks(ctx context.Context, m manifest) error {
	for key := range m.Disks {
		if err := s.extract(ctx, m, key, io.Discard); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) check(ctx context.Context, id string, drill bool, validate func(json.RawMessage) error) error {
	return s.locked(ctx, false, func() error {
		m, err := s.read(ctx, id)
		if err != nil {
			return err
		}
		var record *testReceipt
		// The SSH peer negotiates its role for each lock. Restricted clients
		// can still exercise a restore, but cannot revoke or issue receipts.
		role, hasRole := s.objects.(interface{ canMaintain() bool })
		if drill && (m.SeriesID != "" || m.PolicyHash != "") && (!hasRole || role.canMaintain()) {
			all, err := s.inventory(ctx)
			if err != nil {
				return err
			}
			latest := slices.IndexFunc(all, func(candidate manifest) bool { return candidate.Series() == m.Series() })
			if latest >= 0 && all[latest].ID == id {
				record = &testReceipt{}
			}
		}
		return s.checkLocked(ctx, m, drill, validate, record)
	})
}

func (d disk) checkReadback(ctx context.Context, key string, r io.Reader) error {
	h := newVerifier(d)
	buf := make([]byte, min(d.Size, chunkSize))
	for remaining := d.Size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(r, buf[:min(remaining, int64(len(buf)))])
		if err != nil {
			return err
		}
		h.add(buf[:n])
		remaining -= int64(n)
	}
	if !h.valid(key) {
		return fmt.Errorf("restore readback failed: %s", key)
	}
	return ctx.Err()
}
