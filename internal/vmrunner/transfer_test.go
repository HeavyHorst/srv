package vmrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"srv/internal/storage"
	"srv/internal/transfer"
)

// Measure only the cost of authorizing 32 KiB writes, not disk or SSH.
func BenchmarkTransferUnix(b *testing.B) {
	l := transfer.Limits{Rates: [4]int64{transfer.Send: 1 << 40}}
	s, err := transfer.New(l, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	socket := b.TempDir() + "/runner"
	ln, err := net.Listen("unix", socket)
	if err != nil {
		b.Fatal(err)
	}
	server := &http.Server{Handler: (&Server{transfers: s, limits: l}).Handler()}
	go server.Serve(ln)
	defer server.Close()
	c := NewClient(socket)
	defer c.httpClient.CloseIdleConnections()
	budget, err := c.TransferBudget(b.Context(), &l)
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 32<<10)
	for _, jobs := range []int{1, 4, 16} {
		for _, tc := range []struct {
			name      string
			budget    transfer.Budget
			direction transfer.Direction
		}{
			{"off", transfer.Budget{}, transfer.Send}, {"unrelated", budget, transfer.Receive}, {"quota", budget, transfer.Send},
		} {
			b.Run(fmt.Sprintf("%s/jobs=%d", tc.name, jobs), func(b *testing.B) {
				b.SetBytes(int64(len(buf)))
				b.ReportAllocs()
				var wg sync.WaitGroup
				for i := range jobs {
					wg.Go(func() {
						w := transfer.Writer(tc.budget.Context(b.Context(), ""), io.Discard, tc.direction, "")
						for j := i; j < b.N; j += jobs {
							if _, err := w.Write(buf); err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()
			})
		}
	}
}

func TestTransferCutoverCoversImportGap(t *testing.T) {
	var a storage.PayloadAdmission
	live, cancel := context.WithCancel(t.Context())
	defer cancel()
	pre := MigrationDiskRequest{Action: "receive-disk", PreCopy: true}
	finishLive, _ := pre.admitReceive(live, &a, cancel)
	pack := MigrationDiskRequest{Action: "prepare", PreCopy: true, Plan: &MigrationPlan{}}
	packing, stop := context.WithCancel(t.Context())
	defer stop()
	finishPack, err := pack.admitReceive(packing, &a, stop)
	if err != nil {
		t.Fatal(err)
	}
	reservation := MigrationDiskRequest{Action: "reserve-cutover", Name: "demo", InstanceID: "source", Token: "final", ReceiverPeer: "frontend"}
	release, err := a.Reserve(reservation.Cutover())
	if err != nil || live.Err() == nil || packing.Err() == nil {
		t.Fatal("live pack or receive not interrupted")
	}
	finishPack()
	for _, pack.PreCopy = range []bool{true, false} {
		if _, err := pack.admitReceive(t.Context(), &a, stop); err == nil {
			t.Fatal("source pack admitted during incoming cutover")
		}
	}
	finishLive()
	for _, action := range []string{"base-present", "receive-base", "receive-disk"} {
		q := reservation
		q.Action = action
		if action != "base-present" {
			q.ReceiverLogin = "owner"
		}
		for _, field := range []*string{&q.Name, &q.InstanceID, &q.Token, &q.ReceiverPeer} {
			original := *field
			*field = "other"
			if _, err := q.admitReceive(t.Context(), &a, nil); err == nil {
				t.Fatalf("admitted unrelated %s: %+v", action, q)
			}
			*field = original
		}
		finish, err := q.admitReceive(t.Context(), &a, nil)
		if err != nil {
			t.Fatalf("matching %s refused", action)
		}
		finish()
	}
	if _, err := pre.admitReceive(t.Context(), &a, cancel); err == nil {
		t.Fatal("new live receive admitted before metadata import")
	}
	drop := MigrationDiskRequest{Action: "drop-precopy", PreCopy: true}
	if _, err := drop.admitReceive(t.Context(), &a, cancel); err == nil {
		t.Fatal("cleanup admitted during cutover")
	}
	release()
	finishDrop, err := drop.admitReceive(t.Context(), &a, cancel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reserve(reservation.Cutover()); err == nil {
		t.Fatal("cutover admitted during cleanup")
	}
	finishDrop()
	leave, err := pre.admitReceive(t.Context(), &a, cancel)
	if err != nil {
		t.Fatal("reservation leaked")
	}
	leave()
}

func TestTransferFinalBeforeReservation(t *testing.T) {
	for _, action := range []string{"base-present", "receive-base", "receive-disk"} {
		t.Run(action, func(t *testing.T) {
			var a storage.PayloadAdmission
			q := MigrationDiskRequest{Action: "reserve-cutover", Name: "demo", InstanceID: "source", Token: "final", ReceiverPeer: "frontend"}
			final := q
			final.Action = action
			finish, err := final.admitReceive(t.Context(), &a, nil)
			if err != nil {
				t.Fatal("unreserved final refused")
			}
			if _, err := a.Reserve(q.Cutover()); err == nil {
				t.Fatal("reservation overtook existing final")
			}
			finish()
			release, err := a.Reserve(q.Cutover())
			if err != nil {
				t.Fatal("final admission leaked")
			}
			finish, err = final.admitReceive(t.Context(), &a, nil)
			if err != nil {
				t.Fatal("matching final refused")
			}
			release() // Coordinator disconnected while the stream was active.
			if _, err := a.Reserve(q.Cutover()); err == nil {
				t.Fatal("lost track of final after disconnect")
			}
			finish()
		})
	}
}

func TestTransferPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, raw        string
		invalid, enabled bool
	}{
		{"legacy", `{"pools":{"fast":"vg","thin":"vg/pool"},"devices":{"raw":"/dev/vdb"}}`, false, false},
		{"default", `{"io_groups":{"default":{"read":"20MiB/s"}}}`, false, true},
		{"aliases", `{"pools":{"fast":"vg","thin":"vg/pool"},"io_groups":{"ssd":{"write":"3MiB/s"}},"pool_options":{"thin":{"io_group":"ssd"},"fast":{"io_group":"ssd"}}}`, false, true},
		{"unknown pool", `{"pool_options":{"missing":{"io_group":"default"}}}`, true, false},
		{"unknown group", `{"pools":{"fast":"vg"},"pool_options":{"fast":{"io_group":"missing"}}}`, true, false},
		{"unit", `{"io_groups":{"default":{"write":"200MB/min"}}}`, true, false},
		{"backup conflict", `{"pools":{"fast":"vg","alias":"vg"},"pool_options":{"fast":{"incremental_backup":true},"alias":{"incremental_backup":false}}}`, true, false},
		{"conflict", `{"pools":{"fast":"vg","alias":"vg"},"io_groups":{"ssd":{"read":"1MiB/s"}},"pool_options":{"fast":{"io_group":"ssd"}}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p blockPolicy
			if err := json.Unmarshal([]byte(tc.raw), &p); err != nil {
				t.Fatal(err)
			}
			s, err := p.scheduler(transfer.Limits{})
			if (err != nil) != tc.invalid || (s != nil) != tc.enabled {
				t.Fatalf("enabled=%v err=%v", s != nil, err)
			}
		})
	}
}

func TestTransferStandaloneSessionsShareRunner(t *testing.T) {
	l := transfer.Limits{Rates: [4]int64{transfer.Send: 1}}
	s, err := transfer.New(l, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := &Server{transfers: s, limits: l}
	socket := t.TempDir() + "/runner"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(runner.handleTransfer))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	t.Setenv("SRV_VM_RUNNER_SOCKET", socket)
	for i := 0; i < 2; i++ {
		ctx, err := transfer.StandaloneContext(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		n, err := transfer.Writer(ctx, io.Discard, transfer.Send, "").Write([]byte{1})
		if i == 0 && (n != 1 || err != nil) || i == 1 && (n != 0 || err == nil || ctx.Err() == nil) {
			t.Errorf("session %d: n=%d err=%v", i, n, err)
		}
		cancel()
	}
}

func TestTransferGrantRPC(t *testing.T) {
	l := transfer.Limits{Rates: [4]int64{transfer.Read: 1}}
	s, err := transfer.New(l, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := &Server{transfers: s, limits: l}
	mux := http.NewServeMux()
	mux.HandleFunc(transferPath, runner.handleTransfer)
	mux.HandleFunc("/copy", func(w http.ResponseWriter, r *http.Request) {
		id, p := transfer.Identity(r.Context())
		if id != "copy" || p != transfer.Restore {
			t.Errorf("runner got %s priority %v", id, p)
		}
		if _, err := transfer.Writer(r.Context(), io.Discard, transfer.Read, "").Write([]byte("a")); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(runner.withTransfers(mux))
	defer server.Close()
	c := &Client{baseURL: server.URL, httpClient: &http.Client{Transport: transferTransport{&http.Transport{}}}}
	defer c.httpClient.CloseIdleConnections()
	if _, err := c.TransferBudget(t.Context(), &transfer.Limits{}); err == nil {
		t.Fatal("mismatched policy accepted")
	}
	b, err := c.TransferBudget(t.Context(), &l)
	if err != nil {
		t.Fatal(err)
	}
	ctx := transfer.WithPriority(b.Context(t.Context(), "copy"), transfer.Restore)
	if err := c.post(ctx, "/copy", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	// The runner consumed the only initial byte. A second, service-side
	// budget would let this write succeed before the deadline.
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if n, err := transfer.Writer(ctx, io.Discard, transfer.Read, "").Write([]byte("b")); n != 0 || err == nil || ctx.Err() == nil {
		t.Fatalf("second byte: n=%d err=%v", n, err)
	}
}
