package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Nested in the durable origin claim (VM, disk, incarnation token, DM UUID).
// Unlike SnapshotToken neither slot ever names an active stream.
type backupRef struct {
	Generation, Token, Identity, PoolUUID string
	Size, ThinID                          int64
}

type backupRole uint8

const (
	backupEmpty backupRole = iota
	backupPending
	backupConfirmed
	backupRetired
	backupAmbiguous
)

// The second slot holds either a new candidate or the old parent awaiting
// deletion after the atomic swap. Only the former can be confirmed.
func (c *blockClaim) backupRole(ref backupRef) backupRole {
	switch {
	case ref == (backupRef{}):
		return backupEmpty
	case ref.Token == "" || ref.Identity == "" || ref.Token == c.SnapshotToken ||
		c.PendingBackup.Token == c.ConfirmedBackup.Token ||
		ref.Generation != "" && c.PendingBackup.Generation == c.ConfirmedBackup.Generation:
		return backupAmbiguous
	case ref == c.ConfirmedBackup && ref.Generation != "":
		return backupConfirmed
	case ref != c.PendingBackup:
		return backupAmbiguous
	case ref.Generation == "":
		return backupRetired
	default:
		return backupPending
	}
}

func (p blockPolicy) trackBackup(target string) bool {
	for alias, pool := range p.Pools {
		if opt := p.Options[alias].Incremental; pool == target && opt != nil && !*opt {
			return false
		}
	}
	return true
}

type thinPool struct {
	uuid, mapper, metadataUUID string
	chunk                      int64
	pressure                   bool
}

// New backups and confirmations require successful recovery under the
// exclusive registry lock, after any surviving comparison has finished.
func (c blockClaim) backupPool(ctx context.Context) (thinPool, error) {
	pool, err := c.readBackupPool(ctx)
	if err != nil {
		return pool, err
	}
	return pool, pool.recoverReservation(ctx, blockDir)
}

func (c blockClaim) readBackupPool(ctx context.Context) (thinPool, error) {
	var pool thinPool
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "vg_uuid,lv_uuid,metadata_lv_uuid,lv_name,lv_attr,data_percent,metadata_percent,chunk_size", c.Target)
	if err != nil {
		return pool, err
	}
	f := strings.Split(report, ":")
	if len(f) != 8 || strings.Contains(report, "\n") || f[0] == "" || f[1] == "" || f[2] == "" || c.checkThinZeroing(f[3]+":"+f[4], 't') != nil || f[4][4] != 'a' {
		return pool, errors.New("invalid thin backup pool")
	}
	pool.chunk, err = strconv.ParseInt(f[7], 10, 64)
	if err != nil || pool.chunk < 65536 || pool.chunk%65536 != 0 || pool.chunk > 1<<30 {
		return pool, errors.New("invalid thin chunk size")
	}
	pool.uuid = "LVM-" + strings.ReplaceAll(f[0]+f[1], "-", "")
	pool.metadataUUID = "LVM-" + strings.ReplaceAll(f[0]+f[2], "-", "")
	pool.mapper = strings.ReplaceAll(strings.ReplaceAll(c.Target, "-", "--"), "/", "-")
	// Conservative initial watermark for either data or metadata.
	pool.pressure = f[4][1] != 'w' || f[4][8] != '-'
	for _, field := range f[5:7] {
		used, err := strconv.ParseFloat(field, 64)
		if err != nil || !(used >= 0 && used <= 100) {
			return pool, errors.New("invalid thin usage")
		}
		pool.pressure = pool.pressure || used >= 90
	}
	return pool, nil
}

func (c blockClaim) backupIdentity(ctx context.Context, pool thinPool, generation string, active bool) (backupRef, error) {
	var empty backupRef
	if !canonicalColdUUID(c.SnapshotToken) {
		return empty, errors.New("invalid backup token")
	}
	s, err := c.snapshotStatus(ctx)
	if err != nil {
		return empty, err
	}
	if len(s.attr) != 10 || s.attr[0:2] != "Vr" || s.attr[8] != '-' || active && s.healthy() != nil || !active && s.attr[4] != '-' {
		return empty, errors.New("invalid thin backup state")
	}
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "vg_uuid,lv_uuid,pool_lv_uuid,thin_id,lv_size", c.snapshotLV().lv())
	if err != nil {
		return empty, err
	}
	f := strings.Split(report, ":")
	if len(f) != 5 || "dm/uuid:LVM-"+strings.ReplaceAll(f[0]+f[1], "-", "") != s.identity || "LVM-"+strings.ReplaceAll(f[0]+f[2], "-", "") != pool.uuid || f[4] != strconv.FormatInt(c.Block.SizeBytes, 10) {
		return empty, errors.New("backup identity mismatch")
	}
	id, err := strconv.ParseInt(f[3], 10, 25)
	if err != nil || id <= 0 {
		return empty, errors.New("invalid thin id")
	}
	return backupRef{generation, c.SnapshotToken, s.identity, pool.uuid, c.Block.SizeBytes, id}, nil
}

func (c blockClaim) setBackupActive(ctx context.Context, pool thinPool, ref backupRef, active bool) error {
	mode := "n"
	if active {
		mode = "y"
	}
	for _, state := range []bool{!active, active} {
		got, err := c.backupIdentity(ctx, pool, ref.Generation, state)
		if err != nil {
			return err
		}
		if got != ref {
			return errors.New("backup snapshot changed")
		}
		if state != active {
			if _, err := blockCommand(ctx, "lvchange", "-K", "-a", mode, c.snapshotLV().lv()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (claims blockClaims) dropRef(ctx context.Context, c *blockClaim, ref *backupRef, registry string) error {
	switch c.backupRole(*ref) {
	case backupEmpty:
		return nil
	case backupAmbiguous:
		return errors.New("ambiguous backup ownership")
	}
	old := *c
	old.SnapshotToken = ref.Token
	if err := claims.deleteSnapshotLV(ctx, old, ref.Identity, nil); err != nil {
		return err
	}
	*ref = backupRef{}
	claims[c.Block.Token] = *c
	return atomicColdJSON(registry, claims, 0600)
}

func (claims blockClaims) dropBackups(ctx context.Context, c *blockClaim, registry string) error {
	if err := claims.dropRef(ctx, c, &c.PendingBackup, registry); err != nil {
		return err
	}
	return claims.dropRef(ctx, c, &c.ConfirmedBackup, registry)
}

// Plan on a copy. Publish the whole group only after verifying every LV.
func (c blockClaim) promoteBackup(generation string) (blockClaim, error) {
	parent := c.backupRole(c.ConfirmedBackup)
	if parent == backupConfirmed && c.ConfirmedBackup.Generation == generation {
		return c, nil
	}
	if parent == backupAmbiguous || c.SnapshotToken != "" || c.PendingBackup.Generation != generation || c.backupRole(c.PendingBackup) != backupPending {
		return c, errors.New("no matching pending backup")
	}
	c.ConfirmedBackup, c.PendingBackup = c.PendingBackup, c.ConfirmedBackup
	c.PendingBackup.Generation = "" // A delayed confirmation cannot promote the retired parent.
	return c, nil
}

func (b backupRequest) confirm(ctx context.Context, p blockPolicy, claims blockClaims, registry string) error {
	var changed []blockClaim
	for _, q := range b.Requests {
		c, err := claims.lookup(p, q)
		if err != nil {
			return err
		}
		if !q.validBlockRequest() || c.Block.Device != "" {
			return errors.New("invalid confirmation")
		}
		if !strings.Contains(c.Target, "/") || !p.trackBackup(c.Target) {
			continue
		}
		next, err := c.promoteBackup(b.Generation)
		if err != nil {
			return err
		}
		if next == c {
			continue
		}
		pool, err := c.backupPool(ctx)
		if err != nil {
			return err
		}
		snap := c
		snap.SnapshotToken = c.PendingBackup.Token
		ref, err := snap.backupIdentity(ctx, pool, b.Generation, false)
		if err != nil {
			return err
		}
		if pool.pressure || ref != c.PendingBackup {
			return errors.New("unsafe backup reference")
		}
		changed = append(changed, next)
	}
	if len(changed) == 0 {
		return nil
	}
	for _, c := range changed {
		claims[c.Block.Token] = c
	}
	if err := atomicColdJSON(registry, claims, 0600); err != nil {
		return err
	}
	for _, c := range changed {
		if err := claims.dropRef(ctx, &c, &c.PendingBackup, registry); err != nil {
			return err
		}
	}
	return nil
}

// Caller holds the VM lock. Published manifests omit the original volume
// bindings, so resolve ownership exclusively from the runner registry.
func (b releaseBackupRequest) release(ctx context.Context) error {
	return withBlockRegistry(ctx, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
		return claims.releaseBackup(ctx, b, backupRegistry)
	})
}

func (claims blockClaims) releaseBackup(ctx context.Context, b releaseBackupRequest, registry string) error {
	if !b.valid() {
		return errors.New("invalid backup release")
	}
	var result error
	for token, c := range claims {
		if c.Name != b.Name {
			continue
		}
		ref := &c.PendingBackup
		if ref.Generation != b.Generation {
			if !b.Invalidate || c.ConfirmedBackup.Generation != b.Generation {
				continue
			}
			ref = &c.ConfirmedBackup
		}
		if token == "" || token != c.Block.Token || c.Identity == "" || c.State != "" {
			result = errors.Join(result, errors.New("invalid backup origin claim"))
			continue
		}
		result = errors.Join(result, claims.dropRef(ctx, &c, ref, registry))
	}
	return result
}

const pendingBackupGrace = 15 * time.Minute

// Start the publication grace period only after acquiring the VM lock: an
// earlier disk can already be pending while a later disk is still streaming.
// Startup recovery handles pending slots across runner restarts.
func (role backupRole) expired(now, firstSeen time.Time) bool {
	return role == backupRetired || role == backupPending && !firstSeen.IsZero() && now.Sub(firstSeen) >= pendingBackupGrace
}

// A lost confirmation costs a full read, never a false parent.
func (s *Server) watchBackupPools(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	var seen map[string]time.Time
	for {
		// Don't create a registry on hosts without block volumes.
		if _, err := os.Stat(blockDir); err == nil {
			seen = s.checkBackupPools(ctx, blockRegistry{blockDir, loadBlockState}, seen)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) checkBackupPools(ctx context.Context, r blockRegistry, seen map[string]time.Time) map[string]time.Time {
	// Probe each target once, including reservation recovery under LOCK_EX.
	// Release the registry before taking any VM locks. These results are
	// hints only: neither usage nor the claims are stable across that gap.
	var state blockClaims
	reap := make(map[string]bool)
	err := r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		state = claims
		for _, c := range claims {
			if c.ConfirmedBackup.Token == "" && c.PendingBackup.Token == "" {
				continue
			}
			if _, ok := reap[c.Target]; ok {
				continue
			}
			pool, err := c.readBackupPool(ctx)
			if err != nil {
				s.log.Warn("check backup pool", "target", c.Target, "err", err)
			} else if recoveryErr := pool.recoverReservation(ctx, r.dir); recoveryErr != nil {
				// An ambiguous hold must stay untouched. It does not confer
				// ownership of idle LVs verified separately under the VM lock.
				s.log.Warn("recover backup metadata reservation", "target", c.Target, "err", recoveryErr)
			}
			reap[c.Target] = err == nil && (pool.pressure || !p.trackBackup(c.Target))
		}
		return nil
	})
	if err != nil {
		s.log.Warn("read backup pools", "err", err)
		return seen
	}
	next := make(map[string]time.Time)
	for token, old := range state {
		pending := old.PendingBackup
		if token == "" || token != old.Block.Token || pending.Token == "" && old.ConfirmedBackup.Token == "" {
			continue
		}
		since := seen[pending.Token]
		if !since.IsZero() {
			next[pending.Token] = since
		}
		role := old.backupRole(pending)
		candidate := reap[old.Target] || role.expired(time.Now(), since)
		if !candidate && (pending.Token == "" || !since.IsZero()) {
			continue
		}
		wait, cancel := context.WithTimeout(ctx, time.Second)
		locked, unlock, err := s.lockNameInherited(wait, old.Name)
		if err == nil {
			// A pending token is unique. Starting its clock needs no registry
			// reload; a replacement gets its own clock on the next pass.
			if pending.Token != "" && since.IsZero() {
				next[pending.Token] = time.Now()
			}
			if candidate {
				err = r.withLock(locked, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
					if claims[token] != old || old.State != "" || old.Identity == "" {
						return nil
					}
					pool, err := old.readBackupPool(ctx)
					if err != nil {
						return err
					}
					for _, ref := range []backupRef{pending, old.ConfirmedBackup} {
						if ref.Token != "" && ref.PoolUUID != pool.uuid {
							return errors.New("backup pool identity changed")
						}
					}
					registry := filepath.Join(r.dir, "claims.json")
					if pool.pressure || !p.trackBackup(old.Target) {
						return claims.dropBackups(ctx, &old, registry)
					}
					if role.expired(time.Now(), since) {
						return claims.dropRef(ctx, &old, &old.PendingBackup, registry)
					}
					return nil
				})
			}
			unlock()
		}
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			s.log.Warn("check backup pressure", "name", old.Name, "err", err)
		}
	}
	return next
}
