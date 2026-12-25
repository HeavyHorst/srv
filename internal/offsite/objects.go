package offsite

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"golang.org/x/sys/unix"

	"srv/internal/transfer"
)

// Config names a private directory, SSH store or bucket prefix.
type Config struct {
	StoreID       string   `json:"store_id,omitempty"`
	Incremental   *bool    `json:"incremental,omitempty"`
	ImageMode     string   `json:"image_mode,omitempty"`
	Directory     string   `json:"directory"`
	SSH           string   `json:"ssh"`
	Store         string   `json:"store"`
	IdentityFile  string   `json:"identity_file"`
	KnownHosts    string   `json:"known_hosts"`
	Endpoint      string   `json:"endpoint"`
	Region        string   `json:"region"`
	Bucket        string   `json:"bucket"`
	Prefix        string   `json:"prefix"`
	AccessKey     string   `json:"access_key"`
	SecretKey     string   `json:"secret_key"`
	SessionToken  string   `json:"session_token"`
	EncryptionKey string   `json:"encryption_key"`
	DumpCommand   []string `json:"dump_command"`
	FreezeCommand []string `json:"freeze_command"`
}

type objects interface {
	Get(context.Context, string, int64) ([]byte, error)
	Put(context.Context, string, []byte) error
	Has(context.Context, string) (bool, error)
	List(context.Context, string) ([]string, error)
	Delete(context.Context, string) error
	Lock(context.Context) (func() error, error)
}

type directoryObjects struct {
	root    *os.Root
	mu      sync.Mutex
	lock    *os.File
	pending map[string]string // chunk key -> private scratch file
}
type s3Objects struct {
	client         *minio.Core
	bucket, prefix string

	// Mutations share the lock so uploads can overlap. Unlock waits for all
	// their outcomes before deciding whether it is safe to remove .lock.
	mu        sync.RWMutex
	held      bool
	ambiguous atomic.Bool
}

func openObjects(c Config) (objects, error) {
	return openStoreObjects(c, true)
}

func openStoreObjects(c Config, createDirectory bool) (objects, error) {
	s3 := c.Endpoint != "" || c.Region != "" || c.Bucket != "" || c.Prefix != "" || c.AccessKey != "" || c.SecretKey != "" || c.SessionToken != ""
	if c.SSH != "" || c.Store != "" || c.IdentityFile != "" || c.KnownHosts != "" {
		if c.Directory != "" || s3 {
			return nil, errors.New("SSH, directory and S3 settings are mutually exclusive")
		}
		return openSSH(c)
	}
	if c.Directory != "" {
		if s3 {
			return nil, errors.New("directory and S3 settings are mutually exclusive")
		}
		if createDirectory {
			if err := os.MkdirAll(c.Directory, 0700); err != nil {
				return nil, err
			}
		}
		root, err := os.OpenRoot(c.Directory)
		if err != nil {
			return nil, err
		}
		return &directoryObjects{root: root}, nil
	}
	if c.Endpoint == "" || c.AccessKey == "" || c.SecretKey == "" {
		return nil, errors.New("S3 endpoint, access key and secret key required")
	}
	if err := s3utils.CheckValidBucketNameStrict(c.Bucket); err != nil {
		return nil, err
	}
	if c.Prefix != "" {
		p := strings.TrimSuffix(c.Prefix, "/")
		if !validKey(p) {
			return nil, errors.New("invalid S3 prefix")
		}
		c.Prefix = p + "/"
	}
	if !strings.Contains(c.Endpoint, "://") {
		c.Endpoint = "https://" + c.Endpoint
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid S3 endpoint")
	}
	client, err := minio.NewCore(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(c.AccessKey, c.SecretKey, c.SessionToken),
		Secure: u.Scheme == "https",
		Region: c.Region,
		// Never replay a lost unlock DELETE after another host has acquired the lock.
		MaxRetries: 1,
	})
	if err != nil {
		return nil, err
	}
	return &s3Objects{client: client, bucket: c.Bucket, prefix: c.Prefix}, nil
}

const lockKey = ".lock"
const tempPrefix = ".tmp-"

func validKey(k string) bool {
	return fs.ValidPath(k) && k != "." && k != lockKey && !strings.HasPrefix(k, tempPrefix) && !strings.ContainsAny(k, "\\\x00")
}

func validPrefix(p string) bool {
	return p == "" || strings.HasSuffix(p, "/") && validKey(strings.TrimSuffix(p, "/"))
}

var errOversize = errors.New("object exceeds size limit")

func readObject(r io.Reader, max, size int64) ([]byte, error) {
	if max < 0 {
		return nil, fs.ErrInvalid
	}
	if max < math.MaxInt64 {
		r = io.LimitReader(r, max+1)
	}
	// Index reads supply the exact size as their limit. Leave room to probe
	// EOF without growing a full buffer. Never trust the size in lieu of EOF.
	var b []byte
	var err error
	if size == max && size > 2*chunkSize && size <= maxIndex {
		var buf bytes.Buffer
		buf.Grow(int(size) + bytes.MinRead)
		_, err = buf.ReadFrom(r)
		b = buf.Bytes()
	} else {
		b, err = io.ReadAll(r)
	}
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w of %d bytes", errOversize, max)
	}
	return b, nil
}

func (d *directoryObjects) Has(ctx context.Context, k string) (bool, error) {
	if !validKey(k) {
		return false, fs.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.pending[k]; ok {
		return true, nil
	}
	info, err := d.root.Lstat(k)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("not a regular object: %s", k)
	}
	return true, nil
}

func (d *directoryObjects) Get(ctx context.Context, k string, max int64) ([]byte, error) {
	ok, err := d.Has(ctx, k)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fs.ErrNotExist
	}
	d.mu.Lock()
	if tmp, ok := d.pending[k]; ok {
		k = tmp
	}
	f, err := d.root.Open(k)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var size int64
	if max > 2*chunkSize {
		if info, err := f.Stat(); err == nil {
			size = info.Size()
		}
	}
	return readObject(transfer.Reader(ctx, f, transfer.Read, ""), max, size)
}

const chunkBatch = 128

// Never expose a chunk by its digest until its bytes are durable. After a
// crash Has may reuse any visible chunk without reading it. A crash during
// rename can lose names, but cannot leave a truncated chunk at a final name.
func (d *directoryObjects) flushChunks() error {
	if len(d.pending) == 0 {
		return nil
	}
	// Use the descriptor opened before the writes to catch writeback errors.
	if err := unix.Syncfs(int(d.lock.Fd())); err != nil {
		d.discardChunks()
		return err
	}
	for key, tmp := range d.pending {
		if err := d.root.Rename(tmp, key); err != nil {
			d.discardChunks()
			return err
		}
		delete(d.pending, key)
	}
	return nil
}

func (d *directoryObjects) discardChunks() {
	for key, tmp := range d.pending {
		d.root.Remove(tmp)
		delete(d.pending, key)
	}
}

func (d *directoryObjects) Put(ctx context.Context, k string, b []byte) error {
	if !validKey(k) {
		return fs.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	batch := d.lock != nil && strings.HasPrefix(k, "chunks/")
	if !batch || d.pending[k] != "" {
		if err := d.flushChunks(); err != nil {
			return err
		}
	}
	dir := path.Dir(k)
	if err := d.root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp := tempPrefix + rand.Text()
	f, err := d.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = transfer.Writer(ctx, f, transfer.Write, "").Write(b); err == nil && !batch {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close(), ctx.Err()); err != nil {
		d.root.Remove(tmp)
		return err
	}
	if batch {
		d.pending[k] = tmp
		if len(d.pending) == chunkBatch {
			return d.flushChunks()
		}
		return nil
	}
	if err := d.root.Rename(tmp, k); err != nil {
		d.root.Remove(tmp)
		return err
	}
	// MkdirAll may have created a new shard. Persist its ancestors too,
	// before the caller can evict the last local copy.
	for {
		if err := d.syncDir(dir); err != nil || dir == "." {
			return err
		}
		dir = path.Dir(dir)
	}
}

func (d *directoryObjects) syncDir(dir string) error {
	f, err := d.root.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// A retry may reuse a chunk or observe an absent object after a previous
// rename/unlink succeeded but its directory sync failed. Fence these changes
// before publishing a backup or acknowledging a purge.
func (d *directoryObjects) syncFiles() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lock != nil {
		if err := d.flushChunks(); err != nil {
			return err
		}
		return unix.Syncfs(int(d.lock.Fd()))
	}
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(unix.Syncfs(int(f.Fd())), f.Close())
}

func (d *directoryObjects) List(ctx context.Context, prefix string) ([]string, error) {
	if !validPrefix(prefix) {
		return nil, fs.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.flushChunks(); err != nil {
		return nil, err
	}
	start := path.Clean(prefix)
	var keys []string
	err := fs.WalkDir(d.root.FS(), start, func(k string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if k == start && entry == nil && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if entry.IsDir() || strings.HasPrefix(k, tempPrefix) {
			return nil
		}
		if k == start || !entry.Type().IsRegular() || !validKey(k) {
			return fmt.Errorf("unexpected object: %s", k)
		}
		keys = append(keys, k)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

func (d *directoryObjects) Delete(ctx context.Context, k string) error {
	ok, err := d.Has(ctx, k)
	if err != nil || !ok {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.flushChunks(); err != nil {
		return err
	}
	if err := d.root.Remove(k); err != nil {
		return err
	}
	return d.syncDir(path.Dir(k))
}

func (d *directoryObjects) Lock(ctx context.Context) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock offsite directory: %w", err)
	}
	d.mu.Lock()
	d.lock = f
	d.pending = make(map[string]string)
	d.mu.Unlock()
	return sync.OnceValue(func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.discardChunks()
		d.lock = nil
		return f.Close()
	}), nil
}

func (s *s3Objects) Get(ctx context.Context, k string, max int64) ([]byte, error) {
	if !validKey(k) {
		return nil, fs.ErrInvalid
	}
	r, info, _, err := s.client.GetObject(ctx, s.bucket, s.prefix+k, minio.GetObjectOptions{})
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return readObject(transfer.Reader(ctx, r, transfer.Receive, ""), max, info.Size)
}

func (s *s3Objects) mutate(k string, send func() error) error {
	if !validKey(k) {
		return fs.ErrInvalid
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.held {
		return errors.New("S3 mutation requires the store lock")
	}
	err := send()
	if err != nil {
		// Only a definite rejection rules out a late commit. In particular a
		// cancelled request or a server error may still publish a manifest.
		switch minio.ToErrorResponse(err).StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusPreconditionFailed:
		default:
			s.ambiguous.Store(true)
		}
	}
	return err
}

func (s *s3Objects) Put(ctx context.Context, k string, b []byte) error {
	return s.mutate(k, func() error {
		r := transfer.Reader(ctx, bytes.NewReader(b), transfer.Send, "")
		_, err := s.client.Client.PutObject(ctx, s.bucket, s.prefix+k, r, int64(len(b)), minio.PutObjectOptions{})
		return err
	})
}

func (s *s3Objects) Has(ctx context.Context, k string) (bool, error) {
	if !validKey(k) {
		return false, fs.ErrInvalid
	}
	_, err := s.client.StatObject(ctx, s.bucket, s.prefix+k, minio.StatObjectOptions{})
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return false, nil
	}
	return err == nil, err
}

func (s *s3Objects) List(ctx context.Context, prefix string) ([]string, error) {
	if !validPrefix(prefix) {
		return nil, fs.ErrInvalid
	}
	var keys []string
	opts := minio.ListObjectsOptions{Prefix: s.prefix + prefix, Recursive: true}
	for obj := range s.client.ListObjectsIter(ctx, s.bucket, opts) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		k, ok := strings.CutPrefix(obj.Key, s.prefix)
		if ok && k == lockKey && prefix == "" {
			continue
		}
		if !ok || !strings.HasPrefix(k, prefix) || !validKey(k) {
			return nil, fmt.Errorf("unexpected S3 key: %q", obj.Key)
		}
		keys = append(keys, k)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

func (s *s3Objects) Delete(ctx context.Context, k string) error {
	return s.mutate(k, func() error {
		return s.client.RemoveObject(ctx, s.bucket, s.prefix+k, minio.RemoveObjectOptions{})
	})
}

// Lock requires S3 conditional writes. There is no expiry: after a crash or
// ambiguous failure, stop all users on every host, confirm outstanding requests
// have settled, then manually remove <prefix>/.lock. Never steal a live lock.
func (s *s3Objects) Lock(ctx context.Context) (func() error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		return nil, errors.New("S3 store already locked")
	}
	key := s.prefix + lockKey
	opts := minio.PutObjectOptions{DisableMultipart: true}
	opts.SetMatchETagExcept("*")
	create := func() error {
		token := rand.Text()
		_, err := s.client.Client.PutObject(ctx, s.bucket, key, strings.NewReader(token), int64(len(token)), opts)
		return err
	}
	if err := create(); err != nil {
		return nil, fmt.Errorf("lock s3://%s/%s: %w", s.bucket, key, err)
	}
	// An S3-compatible endpoint may silently ignore If-None-Match. Require
	// proof that the very same operation now fails before touching any data.
	if err := create(); minio.ToErrorResponse(err).StatusCode != http.StatusPreconditionFailed {
		if err == nil {
			err = errors.New("endpoint ignored If-None-Match")
		}
		return nil, fmt.Errorf("cannot verify conditional PUT; retaining s3://%s/%s for manual recovery: %w", s.bucket, key, err)
	}
	s.held = true
	s.ambiguous.Store(false)
	return sync.OnceValue(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.held = false
		if s.ambiguous.Load() {
			return fmt.Errorf("unknown S3 mutation outcome; retaining s3://%s/%s for manual recovery after all requests have settled", s.bucket, key)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	}), nil
}
