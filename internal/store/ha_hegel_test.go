package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"hegel.dev/go/hegel"
	"srv/test/lifecycle"
)

// Cut the two journals independently of runner state. A crash may lose an
// acknowledgement but must never grant ownership or replay a side effect.
func TestHAStateMachine(t *testing.T) {
	limit, opts := lifecycle.Profile(t, 30, 2, 6)
	hegel.Test(t, func(t *hegel.T) {
		ctx := t.Context()
		paths := [2]string{filepath.Join(t.TempDir(), "a.db"), filepath.Join(t.TempDir(), "b.db")}
		var hosts [2]*Store
		open := func(i int) {
			s, err := Open(paths[i])
			if err != nil {
				t.Fatal(err)
			}
			hosts[i] = s
		}
		for i := range hosts {
			open(i)
			defer func() { hosts[i].Close() }()
		}
		initial := beginTestHA(t, hosts[0])
		inst, err := hosts[0].GetInstance(ctx, initial.Name)
		if err != nil {
			t.Fatal(err)
		}
		identity := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}
		if err := hosts[1].BeginHAStandby(ctx, initial, identity); err != nil {
			t.Fatal(err)
		}
		ops := [2]HAOperation{
			advanceTestHA(t, hosts[0], initial, "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"),
			advanceTestHA(t, hosts[1], initial, "reserved", "allocated", "configured", "ready", "standby"),
		}
		owner := 0
		rounds := hegel.Draw(t, hegel.Integers(1, limit))
		for round := 1; round <= rounds; round++ {
			peer := 1 - owner
			id := uuid.NewString()
			type write struct {
				host int
				step string
			}
			action := "switch"
			writes := []write{{owner, "begin"}, {peer, "begin"}, {peer, "prepared"}, {owner, "releasing"}, {owner, "released"}, {peer, "materialize"}, {peer, "acquiring"}}
			if hegel.Draw(t, hegel.Booleans()) {
				writes = append(writes, write{peer, "starting"})
			}
			writes = append(writes, write{peer, "owned"}, write{owner, "standby"})
			if hegel.Draw(t, hegel.Booleans()) {
				action = "recover"
				writes = []write{{owner, "begin"}, {owner, "recovering"}, {peer, "begin"}, {peer, "recovering"}, {peer, "standby"}, {owner, "owned"}}
			}
			// Cut before runner confirmation: the old owner's journal is
			// unchanged and neither a crash nor materialization grants B ownership.
			if round == rounds && hegel.Draw(t, hegel.Booleans()) {
				action = "takeover"
				writes = []write{{peer, "reserve"}, {peer, "promote"}, {peer, "materialize"}}
			}
			if round == rounds && hegel.Draw(t, hegel.Integers(0, 3)) == 0 {
				action = "live"
				writes = []write{{owner, "reserved"}, {peer, "peer-reserved"}, {peer, "peer-isolated"}, {owner, "isolated"}, {owner, "connecting"}, {peer, "peer-standby"}}
			}
			cut := len(writes) - 1
			if round == rounds {
				cut = hegel.Draw(t, hegel.Integers(0, cut))
			}
			for _, w := range writes[:cut+1] {
				i := w.host
				switch w.step {
				case "reserved":
					if _, err := hosts[i].db.ExecContext(ctx, `UPDATE instances SET state='ready', start_request_id='start', start_boot_id='boot', firecracker_pid=42 WHERE id=?`, inst.ID); err != nil {
						t.Fatal(err)
					}
					ops[i], err = hosts[i].BeginHARejoin(ctx, ops[i], id, "ops", ops[i].Source, livePayload)
				case "peer-reserved":
					ops[i], err = hosts[i].BeginHARejoin(ctx, ops[i], id, "node", ops[owner].Source, livePayload)
				case "peer-standby":
					ops[i], err = hosts[i].CompleteHARejoin(ctx, ops[i], "standby")
				case "isolated", "peer-isolated":
					ops[i], err = hosts[i].MarkHAIsolated(ctx, ops[i])
				case "connecting":
					ops[i], err = hosts[i].MarkHAConnecting(ctx, ops[i])
				case "begin":
					ops[i] = transitionTestHA(t, hosts[i], ops[i], id, action)
				case "reserve":
					ops[i], err = hosts[i].BeginHATakeover(ctx, ops[i], id, "ops")
					if err != nil {
						t.Fatal(err)
					}
				case "promote":
					ops[i], err = hosts[i].PromoteHATakeover(ctx, ops[i], `{"proof":"checked"}`)
					if err != nil || ops[i].Generation != ops[owner].Generation+1 || ops[i].Source != ops[owner].Target {
						t.Fatal("wrong takeover intent", ops[i], err)
					}
				case "materialize":
					if err := hosts[i].MaterializeHA(ctx, ops[i], inst, VMPolicy{}); err != nil {
						t.Fatal(err)
					}
				default:
					ops[i] = advanceTestHA(t, hosts[i], ops[i], w.step)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if round != rounds {
				if action == "switch" {
					owner = peer
				}
				continue
			}
			t.Event("ha-cut/" + action + "/" + writes[cut].step)
			for recovery := range 2 {
				owners := 0
				for i, s := range hosts {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					open(i)
					s = hosts[i]
					if err := s.InterruptHA(ctx); err != nil {
						t.Fatal(err)
					}
					want := ops[i]
					if want.Phase != "completed" && want.Phase != "awaiting_proof" {
						want.Phase = "recovery_required"
					}
					got, err := s.HAForName(ctx, inst.Name)
					if err != nil || got != want || s.CheckHAFence(ctx, inst.Name) == nil {
						t.Fatal("lost HA crash fence")
					}
					if got.Phase == "completed" && got.Step == "owned" {
						owners++
					}
					if action == "live" {
						steps := [][2]string{{"reserved", "standby"}, {"reserved", "reserved"}, {"reserved", "isolated"}, {"isolated", "isolated"}, {"connecting", "isolated"}, {"connecting", "standby"}}
						if got.Step != steps[cut][i^owner] || got.Source != ops[owner].Source {
							t.Fatal("unexpected live rejoin checkpoint", cut, i, got)
						}
					}
					if action == "live" && i == owner {
						if recovery == 0 {
							running, err := s.GetInstance(ctx, inst.Name)
							if err != nil || running.FirecrackerPID != 42 || running.StartRequestID != "start" || !got.LiveRejoin {
								t.Fatal("lost running guest", err)
							}
							if _, err := s.db.ExecContext(ctx, `UPDATE instances SET state='stopped', firecracker_pid=0, restart_policy='always', restart_due=100 WHERE id=?`, inst.ID); err != nil {
								t.Fatal(err)
							}
							ops[i], err = s.MarkHARejoinStopped(ctx, got)
							if err != nil || ops[i].Step != got.Step || ops[i].Phase != got.Phase {
								t.Fatal("stop changed checkpoint", ops[i], err)
							}
						} else if live, err := parseLiveRejoin(got.Payload); err != nil || live == nil || !live.Stopped {
							t.Fatal("lost guest stop", got, err)
						}
						if ok, err := s.BeginRestart(ctx, inst.ID, time.Unix(100, 0)); err != nil || ok {
							t.Fatal("rejoin allowed a new start", err)
						}
					}
					if _, err := s.AdvanceHA(ctx, ops[i], ops[i].Step, "running", "{}"); err == nil {
						t.Fatal("replayed interrupted HA write")
					}
				}
				if owners > 1 {
					t.Fatal("two HA owners")
				}
			}
		}
	}, opts...)
}
