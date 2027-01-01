package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/config"
)

// Match ha plan: allow for internal DRBD metadata on every volume before
// rounding up to a whole number of extents (and thin chunks).
func haReplicaSize(size, unit int64) (int64, error) {
	reserve := (16 << 20) + size/1024
	if size <= 0 || size%512 != 0 || unit <= 0 || size > math.MaxInt64-reserve {
		return 0, errors.New("invalid HA replica size")
	}
	n := (size+reserve-1)/unit + 1
	if n > math.MaxInt64/unit {
		return 0, errors.New("HA replica size overflow")
	}
	return n * unit, nil
}

// Caller serializes inventory, placement and durable publication. The witness
// has local minors and a TCP port but never reads the block policy or LVM.
func haReserve(ctx context.Context, h *config.HA, node int, set HASet, others []HASet) (HAPlacement, error) {
	if h == nil || node < 0 || node > 2 || len(set.Sizes) == 0 {
		return HAPlacement{}, errors.New("invalid HA reservation")
	}
	inv, err := ReadHAInventory(ctx)
	if err != nil {
		return HAPlacement{}, err
	}
	dump, err := blockCommand(ctx, "drbdadm", "dump")
	if err != nil {
		return HAPlacement{}, err
	}
	if err := haConfiguredIDs(&inv, dump); err != nil {
		return HAPlacement{}, err
	}
	if node != 2 {
		r := blockRegistry{blockDir, loadBlockState}
		if err := r.reserveCapacity(ctx, h.Data[node].Pool, &inv); err != nil {
			return HAPlacement{}, err
		}
	}
	return haPlacementFor(h, node, set, others, inv)
}

// reserveHA keeps the HA root locked through publication, so no capture
// can start between this check and the durable reservation.
func (r blockRegistry) reserveCapacity(ctx context.Context, pool string, inv *HAInventory) error {
	return r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, _ blockClaims) error {
		target, err := p.target(BlockVolume{Storage: pool})
		if err != nil {
			return err
		}
		if err := checkHAPoolFence(r.dir, target); err != nil {
			return err
		}
		inv.space, err = checkPoolSpace(ctx, r.dir, target, nil)
		if err != nil {
			return err
		}
		if err := inv.space.prepare(ctx, true); err != nil {
			return err
		}
		inv.FreeBytes, inv.AllocationUnit = inv.space.Free, inv.space.Unit
		holds, err := readPoolHolds(r.dir)
		inv.subtractHolds(holds, target, false)
		for _, h := range holds {
			inv.space.hold(h.Sources[target])
		}
		return err
	})
}

// drbdadm normalizes statements to separate lines. Include even remote
// endpoints/minors: a foreign host stanza need not use srv's node names.
func haConfiguredIDs(inv *HAInventory, dump string) error {
	for line := range strings.Lines(dump) {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), ";"))
		if len(fields) == 0 {
			continue
		}
		last := fields[len(fields)-1]
		switch fields[0] {
		case "resource":
			if len(fields) < 2 {
				return errors.New("invalid DRBD resource declaration")
			}
			inv.Resources = append(inv.Resources, HAResource{Name: strings.Trim(fields[1], `"`)})
		case "device":
			if len(fields) == 2 && strings.HasPrefix(last, "/dev/drbd") {
				last = strings.TrimPrefix(last, "/dev/drbd")
			} else if len(fields) < 3 || fields[len(fields)-2] != "minor" {
				return errors.New("unrecognized DRBD device declaration")
			}
			minor, err := strconv.ParseUint(last, 10, 20)
			if err != nil {
				return errors.New("invalid configured DRBD minor")
			}
			inv.UsedMinors = append(inv.UsedMinors, int(minor))
		case "address", "host", "floating":
			if last == "{" && len(fields) > 1 {
				last = fields[len(fields)-2]
			}
			colon := strings.LastIndexByte(last, ':')
			if fields[0] == "host" && colon == -1 && !slices.Contains(fields, "port") && !slices.Contains(fields, "address") {
				continue // host <name>; inherits its address
			}
			port, err := strconv.ParseUint(last[colon+1:], 10, 16)
			if err != nil || port == 0 {
				return errors.New("invalid configured DRBD port")
			}
			inv.UsedPorts = append(inv.UsedPorts, int(port))
		}
	}
	return nil
}

func haPlacementFor(h *config.HA, node int, set HASet, others []HASet, inv HAInventory) (HAPlacement, error) {
	name := (haDRBD{set: set}).name()
	for _, resource := range inv.Resources {
		if resource.Name == name {
			return HAPlacement{}, errors.New("DRBD resource already exists")
		}
	}
	for _, other := range others {
		if other.ResourceID == set.ResourceID || other.RequestID == set.RequestID {
			return HAPlacement{}, errors.New("conflicting HA reservation")
		}
		p := other.Nodes[node]
		inv.UsedPorts = append(inv.UsedPorts, p.Port)
		inv.UsedMinors = append(inv.UsedMinors, p.Minors...)
	}
	if node != 2 {
		allowed := true
		for _, pending := range slices.Concat(others, []HASet{set}) {
			// Verified LVs already consume extents or a full thin rewrite.
			confirmed := inv.space.confirmed[haSpaceKey(pending)]
			for i, size := range pending.Sizes {
				if pending.ResourceID != set.ResourceID && i < len(confirmed.LVs) && slices.Equal(confirmed.Request.Set.Sizes, pending.Sizes) {
					continue
				}
				need, err := haReplicaSize(size, inv.AllocationUnit)
				if err != nil {
					return HAPlacement{}, err
				}
				if inv.space.Unit != 0 {
					category := &inv.space.Budget.Promised
					if pending.ResourceID == set.ResourceID {
						category = &inv.space.Budget.Demand
					}
					inv.space.account(&inv.space.Budget, category, need, inv.space.Unit)
				}
				if need > inv.FreeBytes {
					allowed = false
				} else {
					inv.FreeBytes -= need
				}
			}
		}
		if inv.space.Unit != 0 {
			inv.space.limits.Budget = inv.space.Budget
			if err := inv.space.limits.Admit(inv.space.VG); err != nil {
				return HAPlacement{}, fmt.Errorf("insufficient HA replica capacity: %w", err)
			}
		}
		if !allowed {
			return HAPlacement{}, errors.New("insufficient HA replica capacity")
		}
	}
	ports := haFreeIDs(inv.UsedPorts, h.PortMin, h.PortMax, 1)
	if len(ports) == 0 {
		return HAPlacement{}, errors.New("no free HA port")
	}
	minors := haFreeIDs(inv.UsedMinors, h.MinorMin, h.MinorMax, len(set.Sizes))
	if len(minors) != len(set.Sizes) {
		return HAPlacement{}, errors.New("insufficient free HA minors")
	}
	return HAPlacement{Port: ports[0], Minors: minors}, nil
}

func haFreeIDs(used []int, low, high, count int) []int {
	taken := make(map[int]bool, len(used))
	for _, id := range used {
		taken[id] = true
	}
	var free []int
	for id := low; id <= high && len(free) < count; id++ {
		if !taken[id] {
			free = append(free, id)
		}
	}
	return free
}

func haReplicaClaim(p blockPolicy, pool string, set HASet, index int) (blockClaim, error) {
	if !canonicalColdUUID(set.ResourceID) || !canonicalColdUUID(set.RequestID) || index < 0 || index >= len(set.Sizes) {
		return blockClaim{}, errors.New("invalid HA volume identity")
	}
	b := BlockVolume{Storage: pool, Token: fmt.Sprintf("ha-%s-%d", set.ResourceID, index)}
	target, err := p.target(b)
	return blockClaim{Block: b, Target: target, Image: true}, err
}

// Until the first verified copy, the reservation covers the whole disk set,
// even if some of the LVs already appear in the inventory.
func (hold haPoolHold) replicaSizes(set HASet, target string, unit int64) ([]int64, error) {
	sizes := make([]int64, len(set.Sizes))
	remaining := hold.Replica
	for i, size := range set.Sizes {
		n, err := haReplicaSize(size, unit)
		if err != nil || n > remaining || hold.Pool != target {
			return nil, errors.New("missing or changed HA pool reservation")
		}
		remaining -= n
		sizes[i] = n
	}
	if remaining != 0 {
		return nil, errors.New("changed HA replica reservation size")
	}
	return sizes, nil
}

var openHAReplicaLV = (*blockClaim).open

// Caller holds the resource lock and has matched the exact pending request.
// A tagged LV without a durable UUID is not ours to adopt or remove. Only
// an absent suffix may go through ordinary admission and create-only retry.
func (r blockRegistry) recoverReplicaReceipts(ctx context.Context, pool string, rec *haRecord, dir string) error {
	set := rec.Request.Set
	n := len(rec.LVs)
	pending := rec.Step == "reserved" && rec.Pending == "allocate" && n <= len(set.Sizes)
	complete := rec.Step == "allocated" && rec.Pending == "" && n == len(set.Sizes)
	if filepath.Base(dir) != set.ResourceID || !pending && !complete || rec.Request.Action != "allocate" || len(set.Sizes) == 0 {
		return errors.New("invalid HA allocation intent")
	}
	if t := rec.RoundTarget; t != nil {
		if !t.Capacity || t.Attempted < n || t.Attempted > min(n+1, len(set.Sizes)) || t.Attempted > 0 && t.Pool == "" || t.Configuring || t.Activating || t.AbortID != "" {
			return errors.New("invalid HA target allocation intent")
		}
	}
	return r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		target, err := p.target(BlockVolume{Storage: pool})
		if err != nil {
			return err
		}
		if t := rec.RoundTarget; t != nil && t.Pool != "" && t.Pool != target {
			return errors.New("HA target pool changed")
		}
		holds, err := readPoolHolds(r.dir)
		if err != nil {
			return err
		}
		// Need geometry, not admission: these extents are already allocated.
		sample, err := samplePool(ctx, target, nil)
		if err != nil {
			return err
		}
		sizes, err := holds[haSpaceKey(set)].replicaSizes(set, target, sample.Unit)
		if err != nil {
			return err
		}
		vg, _, _ := strings.Cut(target, "/")
		volumes, err := readVGInventory(ctx, vg, strings.ReplaceAll(sample.VG.UUID, "-", ""), true)
		if err != nil {
			return err
		}
		for i := range set.Sizes {
			c, err := haReplicaClaim(p, pool, set, i)
			if err != nil {
				return err
			}
			c.Block.SizeBytes = sizes[i]
			v, present := volumes[filepath.Base(c.lv())]
			if i >= n {
				if present {
					return fmt.Errorf("unconfirmed HA replica %s; manual recovery required", c.lv())
				}
				continue
			}
			lv := haLV{Path: "/dev/" + c.lv(), UUID: v.id, Size: v.size}
			if !present || v.size != c.Block.SizeBytes || lv != rec.LVs[i] {
				return errors.New("HA replica receipt changed; manual recovery required")
			}
			c.Identity = "dm/uuid:LVM-" + strings.ReplaceAll(sample.VG.UUID+v.id, "-", "")
			f, err := openHAReplicaLV(&c, ctx, false)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := claims.available(c); err != nil {
				return err
			}
			if id, err := haReplicaUUID(ctx, c, set.RequestID); err != nil || id != lv.UUID {
				return errors.Join(err, errors.New("HA replica identity changed; manual recovery required"))
			}
		}
		return nil
	})
}

// lvcreate is create-only. A failure (including lost output or a failed
// postcondition) must leave any LV for recovery, never adopt or remove it.
func (r blockRegistry) allocateReplica(ctx context.Context, pool string, set HASet, index int) (haLV, error) {
	return r.allocateReplicaWithIntent(ctx, pool, set, index, nil)
}

func (r blockRegistry) allocateReplicaWithIntent(ctx context.Context, pool string, set HASet, index int, beforeCreate func(string) error) (haLV, error) {
	var lv haLV
	err := r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		c, err := haReplicaClaim(p, pool, set, index)
		if err != nil {
			return err
		}
		if err := checkHAPoolFence(r.dir, c.Target); err != nil {
			return err
		}
		space, err := checkPoolSpace(ctx, r.dir, c.Target, nil)
		if err != nil {
			return err
		}
		holds, err := readPoolHolds(r.dir)
		if err != nil {
			return err
		}
		owner := haSpaceKey(set)
		sizes, err := holds[owner].replicaSizes(set, c.Target, space.Unit)
		if err != nil {
			return err
		}
		c.Block.SizeBytes = sizes[index]
		space.hold(holds[owner].Sources[c.Target])
		if err := space.prepare(ctx, true); err != nil {
			return err
		}
		space.hold(math.MaxInt64 - space.outstanding(holds).available(math.MaxInt64, c.Target, owner, true))
		// Earlier disks are now visible in LVM. Keep the entire unallocated
		// suffix covered, not only this lvcreate.
		for _, need := range sizes[index:] {
			space.charge(need, 1)
		}
		if err := space.admit(ctx); err != nil {
			return fmt.Errorf("insufficient HA replica capacity: %w", err)
		}
		args := []string{"-y", "-n", filepath.Base(c.lv()), "--addtag", "srv." + c.Block.Token, "--addtag", "srv.request." + set.RequestID}
		amount := fmt.Sprintf("%dB", c.Block.SizeBytes)
		if strings.Contains(c.Target, "/") {
			args = append(args, "-V", amount, "-T", c.Target)
		} else {
			args = append(args, "-L", amount, c.Target)
		}
		if beforeCreate != nil {
			if err := beforeCreate(c.Target); err != nil {
				return err
			}
			// An abort may arrive while lvcreate is running. Finish the UUID
			// proof for this one LV so teardown can identify it safely. The
			// next allocation still observes the original cancellation.
			if err := ctx.Err(); err != nil {
				return err
			}
			ctx = context.WithoutCancel(ctx)
		}
		if _, err := blockCommand(ctx, "lvcreate", args...); err != nil {
			return err
		}
		f, err := c.open(ctx, true)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := claims.available(c); err != nil {
			return err
		}
		id, err := haReplicaUUID(ctx, c, set.RequestID)
		if err != nil {
			return err
		}
		if err := c.initializeLV(ctx, f); err != nil {
			return err
		}
		lv = haLV{Path: "/dev/" + c.lv(), UUID: id, Size: c.Block.SizeBytes}
		return nil
	})
	return lv, err
}

var haLVMID = regexp.MustCompile(`^[a-zA-Z0-9]{6}(-[a-zA-Z0-9]{4}){5}-[a-zA-Z0-9]{6}$`)

const haReplicaColumns = "vg_uuid,lv_uuid,lv_tags,lv_attr,pool_lv,origin_uuid,lv_descendants"

func haReplicaUUID(ctx context.Context, c blockClaim, request string) (string, error) {
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--separator", ":", "-o", haReplicaColumns, c.lv())
	if err != nil {
		return "", err
	}
	return haMatchReplica(c, request, report)
}

func haMatchReplica(c blockClaim, request, report string) (string, error) {
	f := strings.Split(report, ":")
	if len(f) != 7 || !haLVMID.MatchString(f[0]) || !haLVMID.MatchString(f[1]) ||
		c.Identity != "dm/uuid:LVM-"+strings.ReplaceAll(f[0]+f[1], "-", "") || f[5] != "" || f[6] != "" {
		return "", errors.New("unexpected HA LV identity or snapshot relationship")
	}
	if !replicaTagsMatch(f[2], c.Block.Token, request) {
		return "", errors.New("HA LV ownership mismatch; manual recovery required")
	}
	_, pool, thin := strings.Cut(c.Target, "/")
	attr := f[3]
	if len(attr) != 10 || attr[1] != 'w' || attr[4] != 'a' || attr[8] != '-' || f[4] != pool ||
		thin && (attr[0] != 'V' || attr[7] != 'z') || !thin && attr[0] != '-' {
		return "", errors.New("unexpected HA LV type, pool or health")
	}
	return f[1], nil
}

func replicaTagsMatch(raw, token, request string) bool {
	tags := strings.Split(raw, ",")
	for _, tag := range tags {
		if strings.HasPrefix(tag, "srv.") && tag != "srv."+token && tag != "srv.request."+request {
			return false
		}
	}
	return slices.Contains(tags, "srv."+token) && slices.Contains(tags, "srv.request."+request)
}

func (c *blockClaim) bindReplica(size int64, lv haLV) error {
	minimum, err := haReplicaSize(size, 1)
	if err != nil || lv.Size < minimum || lv.Path != "/dev/"+c.lv() || !haLVMID.MatchString(lv.UUID) {
		return errors.New("invalid HA LV receipt")
	}
	c.Block.SizeBytes = lv.Size
	return nil
}

// Keep all lower devices pinned under the registry lock until one fresh LVM
// report has matched every kernel identity. LVM may reorder the rows.
func verifyHAReplicas(ctx context.Context, pool string, set HASet, lvs []haLV, ref *haReference) error {
	if len(lvs) == 0 || len(lvs) != len(set.Sizes) {
		return errors.New("missing HA replica")
	}
	return withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		args := []string{"--noheadings", "--separator", ":", "-o", "vg_name,lv_name,lv_kernel_major,lv_kernel_minor," + haReplicaColumns}
		pins := make([]blockClaim, len(lvs))
		for i, lv := range lvs {
			c, err := haReplicaClaim(p, pool, set, i)
			if err != nil {
				return err
			}
			if err := c.bindReplica(set.Sizes[i], lv); err != nil {
				return err
			}
			f, err := os.Open(lv.Path)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := c.inspectKernel(int(f.Fd()), 0, false); err != nil {
				return err
			}
			if err := claims.available(c); err != nil {
				return err
			}
			pins[i] = c
			args = append(args, c.lv())
		}
		if ref != nil {
			disks, err := ref.Backup.bindReplicas(blockDir, p, claims, pool, lvs)
			if err != nil {
				return err
			}
			if err := ref.check(ctx, disks, claims, ""); err != nil {
				return err
			}
			for i, disk := range disks {
				pins[i].SnapshotToken = disk.origin.SnapshotToken
			}
		}
		report, err := blockCommand(ctx, "lvs", args...)
		if err != nil {
			return err
		}
		return matchHAReplicas(pins, lvs, set.RequestID, report)
	})
}

func matchHAReplicas(pins []blockClaim, lvs []haLV, request, report string) error {
	rows := make(map[string]string, len(pins))
	for line := range strings.SplitSeq(report, "\n") {
		key, data, ok := strings.Cut(strings.TrimSpace(line), ":")
		name, data, named := strings.Cut(data, ":")
		path := key + "/" + name
		if !ok || !named || data == "" || rows[path] != "" {
			return errors.New("ambiguous HA replica report")
		}
		rows[path] = data
	}
	if len(rows) != len(pins) {
		return errors.New("incomplete HA replica report")
	}
	for i, c := range pins {
		data, ok := strings.CutPrefix(rows[c.lv()], fmt.Sprintf("%d:%d:", unix.Major(c.Rdev), unix.Minor(c.Rdev)))
		if !ok {
			return errors.New("HA replica device changed")
		}
		if c.SnapshotToken != "" {
			data, ok = strings.CutSuffix(data, ":srv-"+c.SnapshotToken)
			if !ok {
				return errors.New("HA reference descendant changed")
			}
			data += ":"
		}
		id, err := haMatchReplica(c, request, data)
		if err != nil || id != lvs[i].UUID {
			return errors.Join(err, errors.New("HA LV UUID changed"))
		}
	}
	return nil
}

func haPurgeLV(ctx context.Context, pool string, set HASet, index int, lv haLV) error {
	return (blockRegistry{blockDir, loadBlockState}).purgeReplica(ctx, pool, set, index, lv, nil)
}

var openHAPurgeLV = (*blockClaim).open

func (r blockRegistry) purgeReplica(ctx context.Context, pool string, set HASet, index int, lv haLV, target *haTargetState) error {
	return r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		c, err := haReplicaClaim(p, pool, set, index)
		if err != nil {
			return err
		}
		if target != nil {
			if c.Target != target.Pool {
				return errors.New("HA target pool changed before purge")
			}
			present, err := c.lvPresent(ctx, claims)
			if err != nil || !present {
				return err // includes lost lvremove acknowledgements
			}
			if lv.UUID == "" {
				return errors.New("unconfirmed HA target allocation; manual recovery required")
			}
		}
		if err := c.bindReplica(set.Sizes[index], lv); err != nil {
			return err
		}
		f, err := openHAPurgeLV(&c, ctx, false)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := claims.available(c); err != nil {
			return err
		}
		id, err := haReplicaUUID(ctx, c, set.RequestID)
		if err != nil {
			return err
		}
		if id != lv.UUID {
			return errors.New("HA LV UUID changed")
		}
		if err := f.Close(); err != nil {
			return err
		}
		// Match again inside LVM's VG lock, not just by a reusable name.
		vg, name, _ := strings.Cut(c.lv(), "/")
		selection := fmt.Sprintf("vg_name=%s && lv_name=%s && lv_uuid=%s && lv_tags={srv.%s,srv.request.%s} && lv_descendants=[]", vg, name, id, c.Block.Token, set.RequestID)
		if _, err := blockCommand(ctx, "lvremove", "-y", "--select", selection); err != nil {
			return err
		}
		present, err := c.lvPresent(ctx, claims)
		if err != nil {
			return err
		}
		if present {
			return errors.New("HA LV still present after purge")
		}
		return nil
	})
}
