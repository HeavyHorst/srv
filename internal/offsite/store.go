// Package offsite publishes backup generations in a directory, S3 or SSH store.
package offsite

import (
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

type Store struct {
	objects
	converters desync.Converters
	seal       cipher.AEAD
	dump       []string
}

type Info struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	InstanceID    string    `json:"instance_id"`
	CreatedAt     time.Time `json:"created_at"`
	SizeBytes     int64     `json:"size_bytes"`
	UploadedBytes int64     `json:"uploaded_bytes"`
}

type manifest struct {
	Info
	Version int             `json:"version"`
	VM      json.RawMessage `json:"vm"`
	Disks   map[string]disk `json:"disks"`
}

type disk struct {
	Size      int64    `json:"size"`
	IndexHash string   `json:"index_sha256,omitempty"`
	Parts     []string `json:"parts,omitempty"`
	Hash      string   `json:"sha256"`
}

const diskPattern = `(rootfs|dump|volume-` + model.VolumeIDPattern + `)`

var diskID = regexp.MustCompile(`^` + diskPattern + `$`)

func Open(c Config) (*Store, error) {
	if len(c.DumpCommand) > 0 && !filepath.IsAbs(c.DumpCommand[0]) {
		return nil, errors.New("dump_command requires an absolute executable path")
	}
	s := &Store{converters: desync.Converters{desync.Compressor{}}, dump: c.DumpCommand}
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
	s.objects, err = openObjects(c)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) locked(ctx context.Context, create bool, fn func() error) error {
	return s.lockedKind(ctx, create, "vm", fn)
}

// Pin the retention domain as well as the encryption format. In particular,
// backup vacuum must never collect the only copy of an evicted cold disk.
func (s *Store) lockedKind(ctx context.Context, create bool, kind string, fn func() error) (err error) {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if e := unlock(); e != nil {
			err = errors.Join(err, ErrUnlock, e)
		}
	}()
	const key = "srv-store-v1"
	marker := key
	if kind != "vm" {
		marker += ":" + kind
	}
	b, err := s.Get(ctx, key, 256)
	if errors.Is(err, fs.ErrNotExist) && create {
		keys, e := s.objects.List(ctx, "")
		if e != nil {
			return e
		}
		if len(keys) > 0 {
			return errors.New("expected empty backup namespace")
		}
		if err = s.Put(ctx, key, s.encode(key, []byte(marker))); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if plain, e := s.decode(key, b); e != nil || string(plain) != marker {
		return errors.New("backup store kind, format or encryption key mismatch")
	}
	return fn()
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

func (s *Store) manifestIDs(ctx context.Context, valid func(string) bool) ([]string, error) {
	keys, err := s.objects.List(ctx, "manifests/")
	if err != nil {
		return nil, err
	}
	for i, k := range keys {
		id := strings.TrimSuffix(strings.TrimPrefix(k, "manifests/"), ".json")
		if k != manifestKey(id) || !valid(id) {
			return nil, fmt.Errorf("unexpected manifest %q", k)
		}
		keys[i] = id
	}
	// Overlapping listing pages must never make a generation its own replacement.
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

func (s *Store) readManifest(ctx context.Context, id string, limit int64, dst any) error {
	k := manifestKey(id)
	data, err := s.Get(ctx, k, limit)
	if err != nil {
		return err
	}
	b, err := s.decode(k, data)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

// Only the manifest makes a generation visible. Never publish a manifest
// that exceeds the corresponding reader's limit after encryption.
func (s *Store) publish(ctx context.Context, id string, limit int64, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	k := manifestKey(id)
	data := s.encode(k, b)
	if int64(len(data)) > limit {
		return errors.New("oversize backup manifest")
	}
	return s.Put(ctx, k, data)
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
	if err = s.readManifest(ctx, id, maxVMManifest, &m); err != nil {
		return m, err
	}
	source, err := m.validateSource()
	if err != nil || source != m.InstanceID || m.Version != 1 || m.ID != id || m.CreatedAt.IsZero() {
		return m, errors.New("invalid backup manifest")
	}
	return m, nil
}

type SaveDisk = func(id string, size int64, native bool, stream Stream) error

// RunProducer owns the process group through stdout draining. CommandContext
// alone stops watching when the shell exits, even if its children hold the pipe.
func RunProducer(ctx context.Context, cmd *exec.Cmd) error {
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
	m := manifest{Version: 1, Info: Info{ID: uuid.NewString(), Name: name, CreatedAt: time.Now().UTC()}, Disks: make(map[string]disk)}
	var committed Info
	err := s.locked(ctx, true, func() error {
		remaining := vmDiskBudget
		save := func(id string, size int64, native bool, stream Stream) error {
			if _, ok := m.Disks[id]; ok || !diskID.MatchString(id) || native && !strings.HasPrefix(id, "volume-") {
				return errors.New("invalid or repeated disk")
			}
			if remaining < diskEntryBytes {
				return errors.New("backup disk inventory exceeds manifest limit")
			}
			var d disk
			var n int64
			var err error
			if native {
				d, n, err = s.upload(ctx, indexKey(m.ID, id), size, stream)
			} else {
				d, n, err = s.saveStream(ctx, size, (remaining-diskEntryBytes)/partEntryBytes, stream)
			}
			if err != nil {
				return fmt.Errorf("save %s: %w", id, err)
			}
			remaining -= diskEntryBytes + len(d.Parts)*partEntryBytes
			m.Disks[id] = d
			m.SizeBytes += d.Size
			m.UploadedBytes += n
			return nil
		}
		if len(s.dump) > 0 {
			if err := save("dump", -1, false, func(ctx context.Context, w io.Writer) error {
				cmd := exec.Command(s.dump[0], s.dump[1:]...)
				cmd.Env = append(os.Environ(), "SRV_BACKUP_VM="+name)
				cmd.Stdout = transfer.Writer(ctx, w, transfer.Read, "")
				return RunProducer(ctx, cmd)
			}); err != nil {
				return err
			}
		}
		var err error
		m.VM, err = capture(save)
		if err != nil {
			return err
		}
		m.InstanceID, err = m.validateSource()
		if err != nil {
			return err
		}
		if err := s.syncFiles(); err != nil {
			return err
		}
		if err := s.publish(ctx, m.ID, maxVMManifest, m); err != nil {
			return err
		}
		committed = m.Info
		return nil
	})
	return committed, err
}

func (s *Store) inventory(ctx context.Context) ([]manifest, error) {
	ids, err := s.manifestIDs(ctx, validGenerationID)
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
		if err := validate(m.VM); err != nil {
			return err
		}
		if !drill {
			return s.verifyDisks(ctx, m)
		}
		for key, d := range m.Disks {
			f, err := os.CreateTemp("", "srv-restore-test-")
			if err != nil {
				return err
			}
			if err := os.Remove(f.Name()); err != nil {
				f.Close()
				return err
			}
			err = s.extract(ctx, m, key, transfer.Writer(ctx, f, transfer.Write, ""))
			if err == nil {
				err = ctx.Err()
			}
			if err == nil {
				err = f.Sync()
			}
			if err == nil {
				err = d.checkReadback(ctx, key, transfer.Reader(ctx, io.NewSectionReader(f, 0, d.Size), transfer.Read, ""))
			}
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

func (d disk) checkReadback(ctx context.Context, key string, r io.Reader) error {
	h := sha256.New()
	buf := make([]byte, min(d.Size, 1<<20))
	for remaining := d.Size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(r, buf[:min(remaining, int64(len(buf)))])
		if err != nil {
			return err
		}
		h.Write(buf[:n])
		remaining -= int64(n)
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != d.Hash {
		return fmt.Errorf("restore readback failed: %s", key)
	}
	return ctx.Err()
}
