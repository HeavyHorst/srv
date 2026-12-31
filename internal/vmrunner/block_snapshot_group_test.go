package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSnapshotGroupPreflight(t *testing.T) {
	for _, target := range []string{"vg", "vg/pool"} {
		t.Run(target, func(t *testing.T) {
			dir := t.TempDir()
			p := blockPolicy{Pools: map[string]string{"fast": target, "alias": target}}
			claims := blockClaims{}
			r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) { return p, claims, nil }}
			g := snapshotBlocksRequest{Name: "vm"}
			// Each cut rounds to 45 MiB. Rounding the sum instead of each
			// LV would leave one thin chunk or VG extent below the stop.
			size := int64(45<<20 - 65536 + 512)
			report := "a:p:m:pool:twi-aotz--:0:0:65536:104857600:67108864"
			if target == "vg" {
				size = (44<<20 + 512) * 4
				report = ""
			}
			installAdmissionLVM(t, dir, 1<<20, 99, 99, report)
			for _, id := range []string{"fast", "alias"} {
				b := BlockVolume{Storage: id, Token: id, SizeBytes: size}
				claims[id] = blockClaim{Name: g.Name, ID: id, Target: target, Identity: "dm/uuid:LVM-" + id, Block: b}
				g.Requests = append(g.Requests, BlockRequest{ID: id, Block: b})
			}
			before := maps.Clone(claims)
			one := snapshotBlocksRequest{g.Name, g.Requests[:1]}
			if err := one.checkSpace(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			if err := g.checkSpace(t.Context(), r); err == nil || !strings.Contains(err.Error(), "needs") {
				t.Fatal("combined cuts did not hit the stop level", err)
			}
			if !maps.Equal(before, claims) {
				t.Fatal("preflight mutated claims")
			}
			if err := one.checkSpace(t.Context(), r); err != nil {
				t.Fatal("preflight retained space", err)
			}
		})
	}
}

func TestSnapshotBlocks(t *testing.T) {
	requests := []BlockRequest{
		{ID: "logs", Action: "release", Block: BlockVolume{SizeBytes: 3}},
		{Name: "vm", ID: "db", Block: BlockVolume{SizeBytes: 2}},
	}
	for _, mode := range []string{"ok", "pin", "health", "thaw", "underread", "consume"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			first, writer := io.Pipe()
			pinned := make(chan struct{})
			failure := errors.New(mode)
			var finished []string
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var g snapshotBlocksRequest
				if r.URL.Path != snapshotBlocksEndpoint || r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&g) != nil || g.Name != "vm" || len(g.Requests) != 2 {
					t.Error("expected one group request")
					return
				}
				g.stream(w, 5, log, func(q BlockRequest) (pinnedSnapshot, error) {
					if q.Name != "vm" || q.Action != "snapshot" {
						t.Errorf("unsafe request %+v", q)
					}
					var file io.ReadCloser = first
					if q.ID == "db" {
						if mode == "pin" {
							return pinnedSnapshot{}, failure
						}
						file = io.NopCloser(strings.NewReader("de"))
						close(pinned)
					}
					return pinnedSnapshot{file, func() error {
						finished = append(finished, q.ID)
						if q.ID == "logs" && mode == "health" {
							return failure
						}
						if mode == "pin" || mode == "health" && q.ID == "db" {
							return errors.New("cleanup failed")
						}
						return nil
					}}, nil
				})
			}))
			c := Client{baseURL: srv.URL, httpClient: srv.Client()}
			var called []string
			err := c.SnapshotBlocks(ctx, "vm", requests, func() error {
				called = append(called, "ready")
				select {
				case <-pinned:
				default:
					t.Error("ready before all pins")
				}
				if mode == "thaw" {
					return failure
				}
				// No disk bytes exist until the response headers arrive.
				_, err := writer.Write([]byte("abc"))
				return err
			}, func(id string, size int64, r io.Reader) error {
				called = append(called, id)
				if mode == "underread" {
					return nil
				}
				if mode == "consume" {
					return failure
				}
				b, err := io.ReadAll(r)
				if err == nil && (int64(len(b)) != size || string(b) != map[string]string{"logs": "abc", "db": "de"}[id]) {
					t.Errorf("%s size=%d got %q", id, size, b)
				}
				return err
			})
			writer.Close()
			srv.Close()
			wantCalls, wantFinished := "ready,logs", "logs,db"
			switch mode {
			case "ok":
				wantCalls = "ready,logs,db"
			case "pin":
				wantCalls, wantFinished = "", "logs"
				if !errors.Is(err, ErrBlockRejected) || !strings.Contains(err.Error(), "pin") || !strings.Contains(err.Error(), "cleanup failed") {
					t.Fatalf("lost setup or cleanup error: %v", err)
				}
			case "thaw":
				wantCalls = "ready"
			}
			if id := map[string]string{"pin": "logs", "health": "db"}[mode]; id != "" && !strings.Contains(logs.String(), `name=vm volume=`+id+` err="cleanup failed"`) {
				t.Fatalf("missing cleanup warning: %s", logs.String())
			}
			if (err == nil) != (mode == "ok") || strings.Join(called, ",") != wantCalls || strings.Join(finished, ",") != wantFinished || ctx.Err() != nil {
				t.Fatalf("calls=%v finished=%v err=%v", called, finished, err)
			}
			if (mode == "thaw" || mode == "consume") && !errors.Is(err, failure) {
				t.Fatalf("lost callback error: %v", err)
			}
		})
	}
}

func TestSnapshotBlocksRejectedBeforeLock(t *testing.T) {
	h := (&Server{}).Handler()
	a := BlockRequest{ID: "logs", Block: BlockVolume{SizeBytes: 1}}
	for _, requests := range [][]BlockRequest{
		nil, {a, a}, {a, {ID: "db", Name: "other", Block: a.Block}},
		{a, {ID: "db"}}, {a, {ID: "db", Block: BlockVolume{SizeBytes: math.MaxInt64}}},
	} {
		body, _ := json.Marshal(snapshotBlocksRequest{Name: "vm", Requests: requests})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, snapshotBlocksEndpoint, bytes.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%+v: status %d", requests, w.Code)
		}
	}
}
