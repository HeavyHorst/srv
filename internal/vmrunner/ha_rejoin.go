package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"
)

// Removing the admin marker alone must not restore the guest API. Keep the
// original resource list outside SQLite until every standby is synchronized.
func (s *Server) checkMaintenanceExit(ctx context.Context) error {
	path := filepath.Join(s.config.JailerBaseDir, ".ha-returning-v1")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !s.haMaintenance {
			return nil
		}
		if s.config.HA == nil {
			return errors.New("missing HA configuration")
		}
		ids, err := s.activeHAResources(s.config.HA.Digest())
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return errors.New("no returning HA resources")
		}
		return atomicColdJSON(path, ids, 0600)
	}
	if err != nil || s.haMaintenance {
		return err
	}
	var ids []string
	if json.Unmarshal(data, &ids) != nil || len(ids) == 0 {
		return errors.New("invalid returning HA inventory")
	}
	node, err := s.haNode()
	if err != nil || node == 2 {
		return errors.New("missing returning host configuration")
	}
	if err := s.rejoinInventory(ids, s.config.HA.Digest()); err != nil {
		return err
	}
	boot, err := hostBootID()
	if err != nil {
		return err
	}
	for _, id := range ids {
		dir := filepath.Join(s.haRoot(), id)
		r, err := readHARecord(dir)
		if err != nil || r.BootID != boot || r.Step != "standby" || r.Request.Action != "recover-standby" || r.Request.Set.Source != 1-node || r.Request.validate(s.config.HA, node) != nil {
			return fmt.Errorf("standby %s not confirmed for this boot", id)
		}
		d := haDRBD{h: s.config.HA, node: node, set: r.Request.Set, lvs: r.LVs, dir: dir}
		if err := r.verifyLVs(ctx, d); err != nil {
			return err
		}
		if err := d.synced(ctx); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(s.config.JailerBaseDir)
}

// Compare the durable runner inventory too: a restored database may omit a
// resource whose old boot still has an ownership receipt on disk.
func (s *Server) rejoinInventory(resources []string, topology string) error {
	active, err := s.activeHAResources(topology)
	if err != nil {
		return err
	}
	if !slices.Equal(active, resources) {
		return errors.New("HA resource inventory changed")
	}
	return nil
}

func (s *Server) activeHAResources(topology string) ([]string, error) {
	entries, err := os.ReadDir(s.haRoot())
	if err != nil {
		return nil, err
	}
	var active []string
	for _, e := range entries {
		r, err := readHARecord(filepath.Join(s.haRoot(), e.Name()))
		if err != nil {
			return nil, err
		}
		if r.Step == "retired" || r.Step == "purged" {
			continue
		}
		if r.Request.Set.Topology != topology || r.Pending != "" {
			return nil, errors.New("unresolved HA runner operation")
		}
		switch r.Step {
		case "owned", "standby", "isolated", "connecting":
		default:
			return nil, errors.New("unfinished HA resource")
		}
		active = append(active, e.Name())
	}
	return active, nil
}

// Only the returning data host may change boots. Its old owner receipt and
// the witness's standby receipt still describe the pre-takeover generation.
func (r haRecord) acceptsRejoin(q HARequest, node int, boot, previous string) bool {
	old := r.Request
	returning := node == 1-q.Set.Source
	if boot == "" || r.BootID == "" || (r.BootID != boot) != returning || r.Pending != "" ||
		old.OperationID != previous || !canonicalColdUUID(previous) || q.OperationID == previous || q.OperationID == q.Set.RequestID {
		return false
	}
	if node == q.Set.Source {
		if r.Step != "owned" || old.Set.Source != node {
			return false
		}
		if old.Action == "takeover" {
			if !r.takeoverReceipt(node) {
				return false
			}
			old.TakeoverBoot = ""
		} else if old.Action != "owned" && old.Action != "acquire" && old.Action != "recover-owner" {
			return false
		}
	} else {
		if node == old.Set.Source {
			if r.Step != "owned" || old.Action != "owned" && old.Action != "acquire" && old.Action != "recover-owner" {
				return false
			}
		} else if r.Step != "standby" || old.Action != "standby" && old.Action != "recover-standby" && old.Action != "switch-standby" {
			return false
		}
		if old.Set.Source != q.Set.Source {
			old.Set.Source = 1 - old.Set.Source
			old.Generation++
		}
	}
	old.Action, old.OperationID = q.Action, q.OperationID
	return reflect.DeepEqual(old, q)
}

// ObserveHALiveOwner samples the local process. The runner checks it against
// the active start receipt and the Firecracker socket on every transition.
func ObserveHALiveOwner(request, boot string, pid int) (HALiveOwner, error) {
	ticks, err := processTicks(pid)
	return HALiveOwner{RequestID: request, BootID: boot, PID: pid, Ticks: ticks}, err
}

func (l HALiveOwner) matches(a *startReceipt, q HARequest, boot string) bool {
	return a != nil && a.State == "started" && a.Name == q.Name && a.InstanceID == q.InstanceID &&
		a.HAResource == q.Set.ResourceID && a.HAGeneration == q.Generation &&
		a.HostBootID == boot && l.BootID == boot && a.RequestID == l.RequestID && a.PID == l.PID && a.Ticks == l.Ticks
}

func (s *Server) bindLiveOwner(d *haDRBD, live HALiveOwner, q HARequest, boot string) error {
	guest, err := s.activeReceipt(q.Name)
	if err != nil || !live.matches(guest, q, boot) {
		return errors.Join(err, errors.New("live HA start receipt mismatch"))
	}
	if err := s.validateRuntime(*guest); err != nil {
		return err
	}
	d.guest = guest
	d.drives, err = haBootDrives(StartRequest{InstanceID: q.InstanceID, Volumes: guest.Volumes}, q)
	return err
}

func (r haRecord) matchesRejoin(q HARequest, proof *HARejoin, boot string) bool {
	return (!r.LiveStopped || proof.Stopped) && reflect.DeepEqual(q, r.Request) && boot == r.BootID && r.Pending == "" &&
		reflect.DeepEqual(proof.Live, r.LiveOwner) && (proof.Live == nil || proof.Previous == r.LivePrevious)
}

// Discovery can recover the original start identity, but cannot reserve a
// stopped guest, change the operation, or substitute any of the three boots.
func (r haRecord) stoppedOwner(q HARequest, p HARejoin, boot string, discovery bool) bool {
	if r.LiveOwner == nil || r.LiveOwner.BootID != boot || r.LiveReservation == nil ||
		r.LiveOwner.RequestID == "" || r.LiveOwner.PID <= 0 || r.LiveOwner.Ticks == 0 ||
		r.LiveReservation.Actor == "" || r.LiveReservation.Boots[q.Set.Source] != boot ||
		r.Step != "isolated" && r.Step != "owned" {
		return false
	}
	for _, id := range r.LiveReservation.Boots {
		if !canonicalColdUUID(id) {
			return false
		}
	}
	if discovery && p.Live == nil {
		p.Live = r.LiveOwner
	}
	return r.matchesRejoin(q, &p, boot) && (discovery || reflect.DeepEqual(p.Reservation, r.LiveReservation))
}

func (r haRecord) checkDirection(proof *HARejoin, local []HAGeneration) error {
	if r.LiveOwner == nil {
		return CheckHALineage(proof.Owner, local)
	}
	g := proof.Grant
	if g == nil || proof.Owner != nil || g.Stopped != proof.Stopped || proof.Stopped != r.LiveStopped ||
		g.OperationID != r.Request.OperationID || g.Generation != r.Request.Generation || g.Owner != *r.LiveOwner {
		return errors.New("invalid live rejoin grant")
	}
	if proof.Stopped {
		return CheckHALineage(g.Lineage, local)
	}
	return CheckHALiveLineage(g.Lineage, local)
}

func (p HARejoin) validProtocol(action, boot string) bool {
	if action == "rejoin-link" && p.Live == nil || action == "rejoin-connect" && p.Live != nil {
		return false
	}
	discovery := action == "rejoin-preflight" && p.Returning == nil && p.Owner == nil && p.Grant == nil && p.Reservation == nil
	if p.Stopped {
		return p.Version == 2 && p.Owner == nil && boot != "" && (p.ExpectedBoot == boot || discovery && p.ExpectedBoot == "") &&
			(discovery || p.Live != nil && action != "rejoin-probe" && action != "rejoin-preflight")
	}
	if p.Live == nil {
		return p.Version == 0 && p.ExpectedBoot == "" && p.Grant == nil && p.Returning == nil && p.Reservation == nil && action != "rejoin-probe"
	}
	return p.Version == 1 && boot != "" && (p.ExpectedBoot == boot || discovery && p.ExpectedBoot == "")
}

// Only the local service supplies the original reservation, never the peer.
type haApplyRequest struct {
	HARequest
	Displaced *HARequest `json:"displaced_disable,omitempty"`
}

func (c *Client) ApplyDisplacedRejoin(ctx context.Context, q, job HARequest) (HAResult, error) {
	var result HAResult
	err := c.post(ctx, haApplyEndpoint, haApplyRequest{q, &job}, &result)
	return result, err
}

func (s *Server) checkDisplacedPreCopy(ctx context.Context, node int, q HARequest, r haRecord, job HARequest) error {
	old := r.Request
	// SQLite can lose its reservation after the runner has already advanced.
	// Reconstruct only the predecessor of that exact isolation request.
	replay := q.Action == "rejoin-isolate" && old.OperationID == q.OperationID
	if replay {
		old.Set.Source = node
		old.Generation--
	}
	old.Action, old.OperationID, old.PreCopy = "precopy-reserve", job.OperationID, job.PreCopy
	if job.PreCopy == nil || job.PreCopy.Direction != "disable" || job.PreCopy.Previous != q.Rejoin.Previous ||
		(job.PreCopy.Owner.BootID == r.BootID) == replay || job.OperationID == q.OperationID || job.Set.Source != node ||
		job.validate(s.config.HA, node) != nil || !reflect.DeepEqual(old, job) {
		return errors.New("wrong displaced HA pre-copy binding")
	}
	unlock, err := s.lockNameContext(ctx, q.Name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.matchHAFence(q); err != nil {
		return err
	}
	j, err := s.readPreCopy(q.Name)
	if err != nil || j.Active != nil && !reflect.DeepEqual(*j.Active, job) {
		return errors.Join(err, errors.New("conflicting HA pre-copy reservation"))
	}
	if replay && (j.Active != nil || j.Aborted[job.OperationID].Digest == "") {
		return errors.New("missing displaced preparation receipt")
	}
	return nil
}

func (s *Server) rejoinHA(ctx context.Context, node int, q HARequest, r haRecord, dir string, displaced *HARequest) (HAResult, error) {
	var zero HAResult
	proof, action := q.Rejoin, q.Action
	returning := node == 1-q.Set.Source
	live := proof.Live
	if live != nil && (!canonicalColdUUID(live.BootID) || live.RequestID == "" || live.PID <= 0 || live.Ticks == 0) {
		return zero, errors.New("incomplete live HA owner identity")
	}
	if returning != s.haMaintenance || s.config.HA.ManagementNodeID == "" {
		return zero, errors.New("rejoin requires an isolated maintenance boot on the returning peer")
	}
	if err := s.rejoinInventory(proof.Resources, q.Set.Topology); err != nil {
		return zero, err
	}
	boot, err := hostBootID()
	if err != nil {
		return zero, err
	}
	if !proof.validProtocol(action, boot) {
		return zero, errors.New("unexpected rejoin protocol or boot")
	}
	q.Rejoin, q.Action = nil, "recover-standby"
	final := "standby"
	if node == q.Set.Source {
		q.Action, final = "recover-owner", "owned"
		if proof.Stopped && !r.stoppedOwner(q, *proof, boot, action == "rejoin-preflight") {
			return zero, errors.New("missing matching live owner reservation")
		}
	} else if proof.Stopped && action == "rejoin-preflight" {
		return zero, errors.New("only owner may recover live reservation")
	}
	if action == "rejoin-preflight" && returning || displaced != nil && action == "rejoin-isolate" {
		replay := displaced != nil && action == "rejoin-isolate" && r.matchesRejoin(q, proof, boot)
		if !replay && !r.acceptsRejoin(q, node, boot, proof.Previous) {
			return zero, errors.New("wrong rejoin predecessor or boot")
		}
		if displaced != nil && action == "rejoin-isolate" {
			// Tombstone before the SQLite handoff, even for a lost reserve.
			// The ordinary isolate follows only after the durable reservation.
			unlock, err := s.lockNameContext(ctx, q.Name)
			if err != nil {
				return zero, err
			}
			defer unlock()
			j, err := s.readPreCopy(q.Name)
			if err != nil || j.Active != nil && !reflect.DeepEqual(*j.Active, *displaced) {
				return zero, errors.Join(err, errors.New("changed displaced preparation"))
			}
			if err := s.abortPreCopy(j, *displaced, j.Aborted[displaced.OperationID].AbortID); err != nil {
				return zero, err
			}
			return HAResult{Set: q.Set, Step: "invalidated", BootID: boot, Previous: displaced.OperationID}, nil
		}
		return HAResult{Set: q.Set, Step: "eligible", BootID: boot}, nil
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir, live: live != nil && !proof.Stopped, stopped: proof.Stopped}
	if node != 2 {
		var unlock func()
		ctx, unlock, err = s.lockNameInherited(ctx, q.Name)
		if err != nil {
			return zero, err
		}
		defer unlock()
		if err := s.matchHAFence(q); err != nil {
			return zero, err
		}
		if d.live && node == q.Set.Source {
			if err := s.bindLiveOwner(&d, *live, q, boot); err != nil {
				return zero, err
			}
		} else if err := s.storageIdleLocked(q.Name); err != nil {
			return zero, err
		}
		d.reference, err = s.readHAReference(dir, r)
		if err != nil {
			return zero, err
		}
	}
	if err := r.verifyLVs(ctx, d); err != nil {
		return zero, err
	}
	if err := d.checkConfig(); err != nil {
		return zero, err
	}
	first := r.Request.OperationID != q.OperationID
	if proof.Reservation != nil && (node != q.Set.Source || proof.Reservation.Actor == "" || proof.Reservation.Boots[node] != boot) {
		return zero, errors.New("invalid owner reservation")
	}
	if !first && action == "rejoin-preflight" && (proof.Stopped || d.guest != nil && r.LiveReservation != nil && r.matchesRejoin(q, proof, boot)) {
		// A crash can leave only the runner fence. Return its original
		// bindings, never a new direction grant or a fresh set of boots.
		if proof.Stopped {
			if err := d.inspect(ctx, "live-source"); err != nil {
				return zero, err
			}
		}
		if err := syncDirectory(dir); err != nil {
			return zero, err
		}
		out := r.result()
		out.Reservation = r.LiveReservation
		if proof.Stopped {
			out.ReservedOwner = r.LiveOwner
		}
		return out, nil
	}
	if action == "rejoin-probe" {
		// The maintenance marker and the old boot on the receipt already
		// prohibit starts. Leave the predecessor intact for a stopped retry.
		if !returning || proof.Grant != nil || !r.acceptsRejoin(q, node, boot, proof.Previous) {
			return zero, errors.New("invalid isolated rejoin probe")
		}
		if err := s.dropHAReference(ctx, dir, false); err != nil {
			return zero, err
		}
		d.reference = nil
		if err := d.attachIsolated(ctx); err != nil {
			return zero, err
		}
		lineage, err := d.lineage(ctx)
		return HAResult{Set: q.Set, Step: "eligible", BootID: boot, Lineage: lineage}, err
	}
	if first {
		if action != "rejoin-isolate" && !(d.live && action == "rejoin-preflight") || !r.acceptsRejoin(q, node, boot, proof.Previous) {
			return zero, errors.New("wrong rejoin predecessor or boot")
		}
	} else if !r.matchesRejoin(q, proof, boot) || action == "rejoin-preflight" || !reflect.DeepEqual(r.LiveReservation, proof.Reservation) {
		return zero, errors.New("changed rejoin request")
	}
	if proof.Grant != nil && (live == nil || !returning || action != "rejoin-link" || proof.Grant.Stopped != proof.Stopped) {
		return zero, errors.New("unexpected live rejoin grant")
	}
	// The first owner check must not revoke the running guest's ownership.
	// Repeat the observation against the isolated peer before reserving.
	var owner []HAGeneration
	if node == q.Set.Source && live != nil && (action == "rejoin-preflight" || action == "rejoin-isolate" && (first || r.Step == "isolated")) {
		owner, err = d.lineage(ctx)
		if err != nil {
			return zero, err
		}
		if d.guest != nil {
			if err := s.validateRuntime(*d.guest); err != nil {
				return zero, err
			}
		}
		if action == "rejoin-isolate" || proof.Returning != nil {
			if err := checkHALineage(owner, proof.Returning, d.live); err != nil {
				return zero, err
			}
		}
	}
	if action == "rejoin-preflight" {
		if node == 2 {
			err = d.inspect(ctx, "recover-up")
		}
		return HAResult{Set: q.Set, Step: "eligible", BootID: boot, Lineage: owner}, err
	}
	// A reserved live operation already probed the isolated attachment.
	// Never recreate it on a stopped retry or after connection authorization.
	var local []HAGeneration
	isolate := action == "rejoin-isolate" && (first || r.Step == "isolated")
	// A durable standby can lose a path before the owner records completion.
	// Keep its receipt intact, but recheck direction before repairing links.
	standby := live != nil && returning && r.Step == "standby"
	reconnecting := action == "rejoin-isolate" && returning && (r.Step == "connecting" || standby)
	if live != nil && reconnecting {
		if _, err := d.missingRejoinPeers(ctx); err != nil {
			return zero, err
		}
	}
	if proof.Stopped && isolate {
		switch {
		case returning:
			local, err = d.lineage(ctx)
		case node == 2:
			err = d.inspect(ctx, "recover-up")
		}
		if err != nil {
			return zero, err
		}
	}
	if first {
		if d.reference != nil {
			if err := s.dropHAReference(ctx, dir, false); err != nil {
				return zero, err
			}
			d.reference = nil
		}
		// Revoke the old grant before attaching any devices, even if srv's
		// SQLite database is later rolled back to the previous generation.
		r.Request, r.Step, r.BootID, r.StandbyOperation, r.TakeoverRechecked = q, "isolated", boot, "", false
		r.LiveOwner, r.LivePrevious, r.LiveReservation = live, "", proof.Reservation
		if live != nil {
			r.LivePrevious = proof.Previous
		}
	}
	if first || proof.Stopped && !r.LiveStopped && (isolate || reconnecting) {
		r.LiveStopped = proof.Stopped
		if err := r.write(dir); err != nil {
			return zero, err
		}
	}
	if err := syncDirectory(dir); err != nil {
		return zero, err
	}
	if r.Step == final && !standby && !(live != nil && action == "rejoin-resume") {
		return r.result(), d.inspect(ctx, "rejoin")
	}
	if r.Step != "isolated" && r.Step != final && !(returning && r.Step == "connecting") {
		return zero, errors.New("invalid rejoin receipt")
	}
	switch action {
	case "rejoin-resume":
		// A may already have connected one path. Check the same isolated
		// receipt and boot above without requiring disconnected peers.
		if returning {
			return zero, errors.New("expected owner or witness rejoin receipt")
		}
		if live != nil && node == q.Set.Source {
			return r.result(), d.inspect(ctx, "live-source")
		}
		if live != nil {
			return r.result(), d.inspect(ctx, "recover-up")
		}
		return r.result(), nil
	case "rejoin-isolate":
		if reconnecting {
			return r.result(), nil
		}
		if proof.Stopped && node != q.Set.Source {
			out := r.result()
			out.Lineage = local
			return out, nil
		}
		if node == 2 {
			return r.result(), d.inspect(ctx, "recover-up")
		}
		if returning {
			if err := d.attachIsolated(ctx); err != nil {
				return zero, err
			}
		}
		out := r.result()
		if live != nil && !returning {
			out.Grant = &HALiveGrant{OperationID: r.Request.OperationID, Generation: r.Request.Generation, Owner: *r.LiveOwner, Stopped: proof.Stopped, Lineage: owner}
			return out, nil
		}
		out.Lineage, err = d.lineage(ctx)
		return out, err
	case "rejoin-connect", "rejoin-link":
		if !returning {
			return zero, errors.New("only returning peer may connect")
		}
		if r.Step == "isolated" {
			local, err := d.lineage(ctx)
			if err != nil {
				return zero, err
			}
			if err := r.checkDirection(proof, local); err != nil {
				return zero, err
			}
			r.Step = "connecting"
			if err := r.write(dir); err != nil {
				return zero, err
			}
		}
		out := r.result()
		out.MoreLinks, err = d.connectRejoin(ctx)
		return out, err
	case "rejoin-finish":
		if returning && r.Step != "connecting" && !standby {
			return zero, errors.New("missing rejoin direction proof")
		}
		check := func(ctx context.Context) error { return d.inspect(ctx, "rejoin") }
		if live != nil && returning {
			err = d.inspect(ctx, "live-target")
			for i := 0; i < 5 && err == errRejoinNegotiating; i++ {
				select {
				case <-ctx.Done():
					return zero, ctx.Err()
				case <-time.After(time.Second):
					err = d.inspect(ctx, "live-target")
				}
			}
			if err == errRejoinSyncing {
				out := r.result()
				out.Step = "connecting"
				return out, nil
			}
		} else if live != nil {
			err = check(ctx)
			if err == nil && d.guest != nil {
				err = s.validateRuntime(*d.guest)
			}
		} else {
			err = haWait(ctx, 30*time.Second, check)
		}
		if err != nil {
			return zero, fmt.Errorf("resync not confirmed: %w", err)
		}
		if standby {
			return r.result(), nil
		}
		r.Step = final
		return r.result(), r.write(dir)
	default:
		return zero, errors.New("unknown rejoin stage")
	}
}
