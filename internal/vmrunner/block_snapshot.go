package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// A full Content-Length is the client's commit signal. Keep the last byte
// until all reads, the final LVM status check and removal have succeeded.
func streamSnapshot(w io.Writer, f io.ReadCloser, size int64, finish func() error) error {
	var last [1]byte
	err := func() (err error) {
		defer func() { err = errors.Join(err, f.Close(), finish()) }()
		if _, err = io.CopyN(w, f, size-1); err != nil {
			return err
		}
		_, err = io.ReadFull(f, last[:])
		return err
	}()
	if err != nil {
		return err
	}
	_, err = w.Write(last[:])
	return err
}

func (c blockClaim) snapshotLV() blockClaim {
	b := c.Block
	b.Token = c.SnapshotToken
	return blockClaim{Target: c.Target, Block: b}
}

// Reserve a quarter of the origin, rounded up to whole sectors.
func (c blockClaim) snapshotSectors() int64 {
	return (c.Block.SizeBytes/512 + 3) / 4
}

func (c blockClaim) checkSnapshotOrigin() error {
	if c.Block.Device != "" || c.Block.Storage == "" || c.Partition || !strings.HasPrefix(c.Identity, "dm/uuid:LVM-") {
		return errors.New("snapshot requires a managed LV")
	}
	return nil
}

func (d *backupDisk) pinSnapshot(ctx context.Context, p blockPolicy, claims blockClaims) error {
	if d.request.Action != "snapshot" || !d.request.validBlockRequest() {
		return errors.New("invalid snapshot request")
	}
	c, err := claims.lookup(p, d.request)
	if err != nil {
		return err
	}
	if c.SnapshotToken != "" {
		if err := claims.removeSnapshot(ctx, &c, backupRegistry, false); err != nil {
			return err
		}
	}
	d.file, err = claims.createSnapshot(ctx, c, backupRegistry, true, &d.cow)
	d.pinned = err == nil
	return err
}

func (c blockClaim) snapshotBytes() int64 {
	if strings.Contains(c.Target, "/") {
		return c.Block.SizeBytes
	}
	return c.snapshotSectors() * 512
}

func (claims blockClaims) createSnapshot(ctx context.Context, c blockClaim, registry string, active bool, cow *thinWrite) (_ *os.File, err error) {
	if err := c.checkSnapshotOrigin(); err != nil {
		return nil, err
	}
	if err := cow.beginSnapshot(ctx, filepath.Dir(registry), c); err != nil {
		return nil, err
	}
	origin, err := os.Open("/dev/" + c.lv())
	if err != nil {
		return nil, err
	}
	defer origin.Close()
	// The live origin may already be open in Firecracker. Verify the same
	// geometry and ownership without requiring the device to be idle.
	if err := c.inspect(ctx, int(origin.Fd()), 0, false, false); err != nil {
		return nil, err
	}

	// Journal a fresh runner-generated name/tag before even attempting
	// lvcreate: a killed or unsuccessful tool can leave an allocation.
	c.SnapshotToken = uuid.NewString()
	claims[c.Block.Token] = c
	if err = atomicColdJSON(registry, claims, 0600); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, claims.removeSnapshot(context.WithoutCancel(ctx), &c, registry, false))
		}
	}()
	snap := c.snapshotLV()
	args := []string{"-y", "-s", "-p", "r", "--addtag", "srv." + c.SnapshotToken, "-n", filepath.Base(snap.lv())}
	if !active {
		// Migration validates the inactive candidate with backupIdentity
		// before thin_delta. Only activate it once the ranges are known.
		_, err = blockCommand(ctx, "lvcreate", append(args, "-a", "n", c.lv())...)
		return nil, err
	}
	args = append(args, "-a", "y")
	if strings.Contains(c.Target, "/") {
		// Thin snapshots default to activation skip. Supplying a size
		// would create a classic COW snapshot instead.
		args = append(args, "-K")
	} else {
		args = append(args, "-L", fmt.Sprintf("%ds", c.snapshotSectors()))
	}
	if _, err = blockCommand(ctx, "lvcreate", append(args, c.lv())...); err != nil {
		return nil, err
	}
	status, err := c.snapshotStatus(ctx)
	if err != nil {
		return nil, err
	}
	if err = status.healthy(); err != nil {
		return nil, err
	}
	snap.Identity = status.identity
	return snap.open(ctx, false)
}

type lvSnapshotStatus struct {
	identity, attr, percent string
	poolUUID, thinID, size  string
}

// Ownership must be provable independently of health: even inactive or
// overflowed snapshots need to be removed after a crash.
func (c blockClaim) snapshotStatus(ctx context.Context) (lvSnapshotStatus, error) {
	var empty lvSnapshotStatus
	_, pool, thin := strings.Cut(c.Target, "/")
	columns := "vg_uuid,lv_uuid,origin_uuid,origin,lv_tags,pool_lv,lv_attr,data_percent"
	kind, fields := "s", 8
	if thin {
		// Read ownership and the thin mapping from the same LVM report.
		columns += ",pool_lv_uuid,thin_id,lv_size"
		kind, fields = "V", 11
	}
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", columns, c.snapshotLV().lv())
	if err != nil {
		return empty, err
	}
	f := strings.Split(report, ":")
	if len(f) != fields || strings.Contains(report, "\n") || f[0] == "" || f[1] == "" || f[2] == "" || f[1] == f[2] ||
		"dm/uuid:LVM-"+strings.ReplaceAll(f[0]+f[2], "-", "") != c.Identity || f[3] != filepath.Base(c.lv()) ||
		!slices.Contains(strings.Split(f[4], ","), "srv."+c.SnapshotToken) || f[5] != pool || !strings.HasPrefix(f[6], kind) {
		return empty, errors.New("unexpected LVM snapshot ownership or origin")
	}
	s := lvSnapshotStatus{identity: "dm/uuid:LVM-" + strings.ReplaceAll(f[0]+f[1], "-", ""), attr: f[6], percent: f[7]}
	if thin && f[8] != "" {
		s.poolUUID = "LVM-" + strings.ReplaceAll(f[0]+f[8], "-", "")
		s.thinID, s.size = f[9], f[10]
	}
	return s, nil
}

func (s lvSnapshotStatus) healthy() error {
	// lv_attr: read-only, active (not I/S for invalid/suspended), healthy.
	if len(s.attr) != 10 || s.attr[1] != 'r' || s.attr[4] != 'a' || s.attr[8] != '-' {
		return errors.New("LVM snapshot not active, healthy and read-only")
	}
	if s.attr[0] == 's' {
		used, err := strconv.ParseFloat(s.percent, 64)
		if err != nil || !(used >= 0 && used < 100) {
			return errors.New("LVM snapshot full or missing valid COW usage")
		}
	}
	return nil
}

func finishSnapshot(ctx context.Context, q BlockRequest) error {
	// Still holding the VM lock, but reload under the registry lock so
	// concurrent updates for other VMs survive this stream.
	return withBlockRegistry(ctx, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
		c := claims[q.Block.Token]
		if c.Name != q.Name || c.ID != q.ID || c.Block != q.Block || c.SnapshotToken == "" {
			return errors.New("snapshot claim changed during stream")
		}
		return claims.removeSnapshot(ctx, &c, blockDir+"/claims.json", true)
	})
}

// Run before publishing the socket. The initial atomic registry read is only
// for discovery: don't create a registry on non-block hosts, require current
// pool configuration, or hold the registry lock while waiting for a VM.
func (s *Server) recoverBlockSnapshots(ctx context.Context) {
	defer func() { go s.watchBackupPools(ctx) }()
	_, pending, err := loadBlockState(false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("read block snapshot intents", "err", err)
		}
		return
	}
	for token, old := range pending {
		if old.SnapshotToken == "" && old.PendingBackup.Token == "" && old.Offsite == nil {
			continue
		}
		locked, unlock, err := s.lockNameInherited(ctx, old.Name)
		if err == nil {
			err = withBlockRegistry(locked, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
				return claims.recoverSnapshot(ctx, token, old, blockDir+"/claims.json")
			})
			unlock()
		}
		if err != nil {
			s.log.Warn("recover block snapshot", "name", old.Name, "volume", old.ID, "err", err)
		}
	}
}

func (claims blockClaims) recoverSnapshot(ctx context.Context, token string, old blockClaim, registry string) error {
	// Another runner may have finished or replaced the stream while we waited.
	if !reflect.DeepEqual(claims[token], old) {
		return nil
	}
	if token == "" || token != old.Block.Token || old.State != "" || old.Identity == "" {
		return errors.New("invalid snapshot origin claim")
	}
	if old.SnapshotToken != "" {
		if err := claims.removeSnapshot(ctx, &old, registry, false); err != nil {
			return err
		}
	}
	for scope, slots := range old.backups {
		// The backend can still be publishing across a runner restart.
		// Only its instance-locked cleanup can discard an active candidate.
		if scope != "" && old.backupRole(scope, slots.Pending) == backupPending {
			continue
		}
		if err := claims.dropRef(ctx, &old, scope, slots.Pending, registry); err != nil {
			return err
		}
	}
	return nil
}

func (claims blockClaims) removeSnapshot(ctx context.Context, c *blockClaim, registry string, checkHealth bool) error {
	var health error
	if c.SnapshotToken != "" && (c.hasBackupToken(c.SnapshotToken) || c.hasMigrationToken(c.SnapshotToken)) {
		return errors.New("snapshot intent aliases a retained reference")
	}
	if err := claims.deleteSnapshotLV(ctx, *c, "", &health); err != nil {
		return errors.Join(health, err)
	}
	if !checkHealth {
		health = nil
	}
	c.SnapshotToken, c.SnapshotMigration = "", ""
	claims[c.Block.Token] = *c
	return errors.Join(health, atomicColdJSON(registry, claims, 0600))
}

func (claims blockClaims) deleteSnapshotLV(ctx context.Context, c blockClaim, identity string, health *error) error {
	id, err := uuid.Parse(c.SnapshotToken)
	if err != nil || id == uuid.Nil || id.String() != c.SnapshotToken || c.Block.Device != "" || c.Block.Storage == "" || !poolNameRE.MatchString(c.Target) {
		return errors.New("invalid LV snapshot intent")
	}
	if _, claimed := claims[c.SnapshotToken]; claimed {
		return errors.New("snapshot token is claimed")
	}
	snap := c.snapshotLV()
	present, err := snap.lvPresent(ctx, claims)
	if err != nil {
		return err
	}
	if present {
		status, err := c.snapshotStatus(ctx)
		if err != nil {
			return err
		}
		if identity != "" && status.identity != identity {
			return errors.New("backup snapshot identity changed")
		}
		if health != nil {
			*health = status.healthy()
		}
		return snap.removeLV(ctx)
	}
	if health != nil {
		*health = errors.New("snapshot disappeared during backup")
	}
	return nil
}
