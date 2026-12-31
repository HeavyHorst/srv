package vmrunner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

// Model bind mounts, which unlike hard links leave st_nlink at one.
func mockHARoundDrives(t *testing.T, s *Server, name string, paths ...string) {
	t.Helper()
	j, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, name)
	if err != nil {
		t.Fatal(err)
	}
	drives := map[string]os.FileInfo{}
	for i, p := range paths {
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		drives[filepath.Join(j.RootDir, fmt.Sprintf("drive-%d", i))] = info
	}
	old := haDriveStat
	t.Cleanup(func() { haDriveStat = old })
	haDriveStat = func(p string) (os.FileInfo, error) {
		if d := drives[p]; d != nil {
			return d, nil
		}
		return nil, os.ErrNotExist
	}
}

func TestHARoundImageJailIdentity(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	q := haCopyFixture()
	q.Disks[0].Block.SizeBytes = 512
	q.Disks = append(q.Disks, HADisk{ID: "block", Attached: true, Block: q.Disks[1].Block}, HADisk{ID: "logs", Attached: true, Block: BlockVolume{SizeBytes: 512}})
	root := filepath.Join(s.config.InstancesDir, q.Name)
	paths := map[int]string{0: filepath.Join(root, "disk", "rootfs.img"), 3: filepath.Join(root, "volumes", "logs", "data.img")}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, 512), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mockHARoundDrives(t, s, q.Name, paths[0], "", paths[3])
	for i, p := range paths {
		if _, err := s.haRoundOrigins(q, nil, false); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p, p+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, 512), 0600); err != nil {
			t.Fatal(err)
		}
		if f, err := s.openHARoundImage(q, i, false); err == nil {
			f.Close()
			t.Fatal("snapshotted replacement", i)
		}
		if _, err := s.haRoundOrigins(q, nil, false); err == nil || !strings.Contains(err.Error(), "jailed drive") {
			t.Fatal("confirmed replacement", i, err)
		}
		if err := os.Rename(p+".old", p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHARoundSpace(t *testing.T) {
	// 21 + 17 MiB of replicas; one 17 MiB COW or three thin copies.
	// Each fits alone. The two jobs together do not.
	for _, tc := range []struct {
		name, target, report string
		source               int64
	}{
		{"thick", "vg", "", 17},
		{"thin-data", "vg/pool", "a:p:m:pool:twi-aotz--:0:0:65536:104857600:67108864", 51},
		{"thin-metadata", "vg/pool", "a:p:m:pool:twi-aotz--:0:0:65536:1073741824:102400", 51},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newColdFixture(t).s
			s.config.HA = testDRBD(t, 0).h
			s.config.HA.Data[0].Pool, s.config.HA.Data[1].Pool = "replica", "replica"
			data := filepath.Dir(s.config.InstancesDir)
			for _, dir := range []string{s.haRoot(), filepath.Dir(storage.DiskReservationPath(data))} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			for name, report := range map[string]string{"lvm": "1048576:70:2048:a", "lvs": tc.report} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+report+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			claims := make(blockClaims)
			registry := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
				return blockPolicy{Pools: map[string]string{"replica": tc.target, "thin": tc.target}}, claims, nil
			}}
			job := func() HARequest {
				q := haCopyFixture()
				q.PreCopy = &HAPreCopy{Direction: "enable"}
				q.Set.ResourceID, q.Set.RequestID = uuid.NewString(), uuid.NewString()
				d := q.Disks[1]
				claims[d.Block.Token] = blockClaim{Name: q.Name, ID: d.ID, Block: d.Block, Identity: "dm/uuid:LVM-" + d.Block.Token, Target: tc.target}
				return q
			}
			a, b := job(), job()
			ctx := t.Context()
			checkHARoundAdmission(t, s, func() error {
				return s.updateRoundSpace(ctx, registry, 0, a, false)
			})
			for range 2 {
				if err := s.updateRoundSpace(ctx, registry, 0, a, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.updateRoundSpace(ctx, registry, 0, b, false); err == nil || !strings.Contains(err.Error(), "combined") {
				t.Fatal("overbooked source", err)
			}
			if err := s.updateRoundSpace(ctx, registry, 1, b, false); err == nil || !strings.Contains(err.Error(), "combined") {
				t.Fatal("overbooked peer", err)
			}
			checkHARoundBusyPayload(t, func(ctx context.Context) error {
				return s.updateRoundSpace(ctx, registry, 0, a, true)
			})
			holds, err := readPoolHolds(dir)
			h := holds[haSpaceKey(a.Set)]
			if err != nil || len(holds) != 1 || h.Sources[tc.target] != tc.source<<20 || h.Replica != 38<<20 {
				t.Fatal(holds, err)
			}
			if err := admitPoolSpace(ctx, dir, tc.target, 16<<20); err == nil {
				t.Fatal("ordinary writer ignored reservations")
			}
			jobs, err := storage.ReadDiskReservations(data)
			layout, _ := haCopyLayout(a)
			n, _ := diskhash.Size(layout)
			id, _ := storage.DiskSpaceID(data)
			if err != nil || len(jobs) != 1 || jobs[haSpaceKey(a.Set)][id] != 3*a.Set.Sizes[0]+2*n+2*storage.PackMetadataBytes {
				t.Fatal(jobs, err)
			}
			leave, err := s.receives.Reserve(storage.Cutover{})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.updateRoundSpace(ctx, registry, 0, a, true); err != nil {
					t.Fatal(err)
				}
			}
			leave()
			if err := s.updateRoundSpace(ctx, registry, 1, b, false); err != nil {
				t.Fatal(err)
			}
			jobs, err = storage.ReadDiskReservations(data)
			if err != nil || len(jobs) != 0 {
				t.Fatal("peer charged source", jobs, err)
			}
			if err := s.updateRoundSpace(ctx, registry, 1, b, true); err != nil {
				t.Fatal(err)
			}
			if err := s.updateRoundSpace(ctx, registry, 0, b, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}
