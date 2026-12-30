package vmrunner

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// The empty scope is the existing local backup, stored in its original
// registry fields. Each store/series gets an independent pair of slots.
type backupSlots struct{ Confirmed, Pending backupRef }

func (c *blockClaim) slots(scope string) backupSlots {
	if scope == "" {
		return backupSlots{c.ConfirmedBackup, c.PendingBackup}
	}
	if c.Offsite == nil {
		return backupSlots{}
	}
	return (*c.Offsite)[scope]
}

func (c *blockClaim) setSlots(scope string, slots backupSlots) {
	if scope == "" {
		c.ConfirmedBackup, c.PendingBackup = slots.Confirmed, slots.Pending
		return
	}
	// Promotion is planned on a copy before committing the entire group.
	refs := make(map[string]backupSlots)
	if c.Offsite != nil {
		maps.Copy(refs, *c.Offsite)
	}
	if slots == (backupSlots{}) {
		delete(refs, scope)
	} else {
		refs[scope] = slots
	}
	c.Offsite = nil
	if len(refs) != 0 {
		c.Offsite = &refs
	}
}

func (c *blockClaim) backups(yield func(string, backupSlots) bool) {
	if !yield("", c.slots("")) || c.Offsite == nil {
		return
	}
	for scope, slots := range *c.Offsite {
		if !yield(scope, slots) {
			return
		}
	}
}

func (c *blockClaim) hasBackupToken(token string) bool {
	for _, slots := range c.backups {
		if token == slots.Confirmed.Token || token == slots.Pending.Token {
			return true
		}
	}
	return false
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
func (c *blockClaim) backupRole(scope string, ref backupRef) backupRole {
	slots := c.slots(scope)
	if ref.Token != "" {
		for other, pair := range c.backups {
			if other != scope && (pair.Confirmed.Token == ref.Token || pair.Pending.Token == ref.Token) {
				return backupAmbiguous
			}
		}
	}
	switch {
	case ref == (backupRef{}):
		return backupEmpty
	case ref.Token == "" || ref.Identity == "" || ref.Token == c.SnapshotToken || c.hasMigrationToken(ref.Token) ||
		slots.Pending.Token == slots.Confirmed.Token ||
		ref.Generation != "" && slots.Pending.Generation == slots.Confirmed.Generation:
		return backupAmbiguous
	case ref == slots.Confirmed && ref.Generation != "":
		return backupConfirmed
	case ref != slots.Pending:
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
	return c.thinIdentity(ctx, pool, generation, active)
}

// HA derives its snapshot token from the job and disk ordinal instead of
// using a bare UUID. Both paths must bind the same LVM mapping identity.
func (c blockClaim) thinIdentity(ctx context.Context, pool thinPool, generation string, active bool) (backupRef, error) {
	var empty backupRef
	s, err := c.snapshotStatus(ctx)
	if err != nil {
		return empty, err
	}
	if len(s.attr) != 10 || s.attr[0:2] != "Vr" || s.attr[8] != '-' || active && s.healthy() != nil || !active && s.attr[4] != '-' {
		return empty, errors.New("invalid thin backup state")
	}
	if s.poolUUID != pool.uuid || s.size != strconv.FormatInt(c.Block.SizeBytes, 10) {
		return empty, errors.New("backup identity mismatch")
	}
	id, err := strconv.ParseInt(s.thinID, 10, 25)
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

func (claims blockClaims) dropRef(ctx context.Context, c *blockClaim, scope string, ref backupRef, registry string) error {
	role := c.backupRole(scope, ref)
	switch role {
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
	slots := c.slots(scope)
	if role == backupConfirmed {
		slots.Confirmed = backupRef{}
	} else {
		slots.Pending = backupRef{}
	}
	c.setSlots(scope, slots)
	claims[c.Block.Token] = *c
	return atomicColdJSON(registry, claims, 0600)
}

func (claims blockClaims) dropBackups(ctx context.Context, c *blockClaim, registry string) error {
	for scope, slots := range c.backups {
		for _, ref := range []backupRef{slots.Pending, slots.Confirmed} {
			if err := claims.dropRef(ctx, c, scope, ref, registry); err != nil {
				return err
			}
		}
	}
	return nil
}

// Plan on a copy. Publish the whole group only after verifying every LV.
func (c blockClaim) promoteBackup(scope, generation string) (blockClaim, error) {
	slots := c.slots(scope)
	parent := c.backupRole(scope, slots.Confirmed)
	if parent == backupConfirmed && slots.Confirmed.Generation == generation {
		return c, nil
	}
	if parent == backupAmbiguous || c.SnapshotToken != "" || slots.Pending.Generation != generation || c.backupRole(scope, slots.Pending) != backupPending {
		return c, errors.New("no matching pending backup")
	}
	slots.Confirmed, slots.Pending = slots.Pending, slots.Confirmed
	slots.Pending.Generation = "" // A delayed confirmation cannot promote the retired parent.
	c.setSlots(scope, slots)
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
		next, err := c.promoteBackup(b.Scope, b.Generation)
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
		pending := c.slots(b.Scope).Pending
		snap.SnapshotToken = pending.Token
		ref, err := snap.backupIdentity(ctx, pool, b.Generation, false)
		if err != nil {
			return err
		}
		if pool.pressure || ref != pending {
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
		if err := claims.dropRef(ctx, &c, b.Scope, c.slots(b.Scope).Pending, registry); err != nil {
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
		slots := c.slots(b.Scope)
		ref := slots.Pending
		if ref.Generation != b.Generation {
			if !b.Invalidate || slots.Confirmed.Generation != b.Generation {
				continue
			}
			ref = slots.Confirmed
		}
		if token == "" || token != c.Block.Token || c.Identity == "" || c.State != "" {
			result = errors.Join(result, errors.New("invalid backup origin claim"))
			continue
		}
		result = errors.Join(result, claims.dropRef(ctx, &c, b.Scope, ref, registry))
	}
	return result
}

// The backend holds its instance lock across publication and this RPC, and
// the handler holds the VM lock. Even retained stores have no live candidates.
func (s *Server) pruneOffsiteBlocks(ctx context.Context, name string, keep []string) error {
	return (blockRegistry{blockDir, loadBlockState}).pruneOffsite(ctx, name, keep)
}

func (r blockRegistry) pruneOffsite(ctx context.Context, name string, keep []string) error {
	registry := filepath.Join(r.dir, "claims.json")
	if _, err := os.Stat(registry); errors.Is(err, os.ErrNotExist) {
		return nil // LOCK_EX would create a registry on non-block hosts.
	} else if err != nil {
		return err
	}
	return r.withLock(ctx, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
		for token, c := range claims {
			if c.Name != name || c.Offsite == nil {
				continue
			}
			if token == "" || token != c.Block.Token || c.Identity == "" || c.State != "" {
				return errors.New("invalid backup origin claim")
			}
			for scope, slots := range *c.Offsite {
				if !canonicalColdUUID(scope) {
					return errors.New("invalid offsite scope")
				}
				if err := claims.dropRef(ctx, &c, scope, slots.Pending, registry); err != nil {
					return err
				}
				if !slices.Contains(keep, scope) {
					if err := claims.dropRef(ctx, &c, scope, slots.Confirmed, registry); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

const pendingBackupGrace = 15 * time.Minute

// Only local publication uses a grace period. An offsite upload can outlive
// the runner's VM lock indefinitely; only the backend can identify orphans.
func (role backupRole) expired(scope string, now, firstSeen time.Time) bool {
	return role == backupRetired || scope == "" && role == backupPending && !firstSeen.IsZero() && now.Sub(firstSeen) >= pendingBackupGrace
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
			s.reapHAReferences(ctx)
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
			// A crashed migration comparison can leave a reservation even
			// when backup tracking is disabled. Only reap backup slots below.
			if c.ConfirmedBackup.Token == "" && c.PendingBackup.Token == "" && c.Offsite == nil && c.MigrationRefs == ([2]backupRef{}) {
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
		if token == "" || token != old.Block.Token || old.PendingBackup.Token == "" && old.ConfirmedBackup.Token == "" && old.Offsite == nil {
			continue
		}
		id := old.PendingBackup.Token
		start := id != "" && seen[id].IsZero()
		if id != "" && !start {
			next[id] = seen[id]
		}
		candidate := reap[old.Target]
		for scope, slots := range old.backups {
			pending := slots.Pending
			candidate = candidate || old.backupRole(scope, pending).expired(scope, time.Now(), seen[pending.Token])
		}
		if !candidate && !start {
			continue
		}
		wait, cancel := context.WithTimeout(ctx, time.Second)
		locked, unlock, err := s.lockNameInherited(wait, old.Name)
		if err == nil {
			// A pending token is unique. Starting its clock needs no registry
			// reload; a replacement gets its own clock on the next pass.
			if start {
				next[id] = time.Now()
			}
			if candidate {
				err = r.withLock(locked, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
					if !reflect.DeepEqual(claims[token], old) || old.State != "" || old.Identity == "" {
						return nil
					}
					pool, err := old.readBackupPool(ctx)
					if err != nil {
						return err
					}
					for _, slots := range old.backups {
						for _, ref := range []backupRef{slots.Pending, slots.Confirmed} {
							if ref.Token != "" && ref.PoolUUID != pool.uuid {
								return errors.New("backup pool identity changed")
							}
						}
					}
					registry := filepath.Join(r.dir, "claims.json")
					if pool.pressure || !p.trackBackup(old.Target) {
						return claims.dropBackups(ctx, &old, registry)
					}
					for scope, slots := range old.backups {
						pending := slots.Pending
						if old.backupRole(scope, pending).expired(scope, time.Now(), seen[pending.Token]) {
							if err := claims.dropRef(ctx, &old, scope, pending, registry); err != nil {
								return err
							}
						}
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
