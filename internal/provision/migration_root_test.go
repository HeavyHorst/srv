package provision

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type portableRootRunner struct {
	rootRunner
	image []byte
	claim vmrunner.BlockRequest
}

func (r *portableRootRunner) CopyBlock(_ context.Context, q vmrunner.BlockRequest, dst io.Writer) error {
	if q != r.claim {
		return errors.New("unexpected source claim")
	}
	_, err := dst.Write(r.image)
	return err
}

func (r *portableRootRunner) WriteVolumeTarget(_ context.Context, q vmrunner.BlockRequest, src io.Reader) error {
	r.claim = q
	var err error
	r.image, err = io.ReadAll(src)
	return err
}

func TestPortableRootFailedReadback(t *testing.T) {
	for _, lose := range []string{"", "cancel"} {
		t.Run("lost-"+lose, func(t *testing.T) {
			ctx := t.Context()
			dst, runner := rootCreateFixture(t)
			image, err := os.ReadFile(dst.cfg.BaseRootFSPath)
			if err != nil {
				t.Fatal(err)
			}
			m := validPortableManifest() // Legacy image archive.
			m.Instance.RootFSSizeBytes = int64(len(image))
			data := portableArtifactTestStream(t, m, map[string][]byte{backupRootFSName: image})
			runner.lose = lose
			runner.copyDisk = func() error { return io.ErrUnexpectedEOF }
			_, _, err = dst.ImportInstanceWithOptions(ctx, model.Actor{}, bytes.NewReader(data), ImportOptions{Storage: "thin"})
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal(err)
			}
			reqs := runner.requests
			if len(reqs) != 3 || reqs[1].Action != "create" || reqs[2].Action != "cancel" || reqs[1].OperationID != reqs[2].OperationID {
				t.Fatal(reqs)
			}
			i, found, err := dst.store.FindInstance(ctx, m.Instance.Name)
			if err != nil || found != (lose == "cancel") {
				t.Fatal(i, err)
			}
			if found {
				receipt, err := dst.store.GetImportReceipt(ctx, i.ID)
				if err != nil || receipt.Phase != "importing" || !strings.Contains(i.RootFSMove, reqs[1].OperationID) {
					t.Fatal(i, receipt, err)
				}
				dst.networkHelper = noopNetworkHelper{}
				dst.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })
				if got, err := dst.Delete(ctx, i.Name); !errors.Is(err, io.ErrUnexpectedEOF) || got != i {
					t.Fatalf("lost cancel changed checkpoint: %+v, %v", got, err)
				}
				runner.lose = ""
				if got, err := dst.Delete(ctx, i.Name); err != nil || got.State != model.StateDeleted || got.RootFSMove != "" {
					t.Fatal(got, err)
				}
				if len(runner.requests) != 5 || runner.requests[3] != reqs[2] || runner.requests[4] != reqs[2] {
					t.Fatal("did not replay exact cancellation", runner.requests)
				}
			}
		})
	}
}

func TestPortableRootInterruptedAllocation(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeFixture(t)
	r := &rootRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}
	p.vmRunner, p.networkHelper = r, noopNetworkHelper{}
	p.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })
	i, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	m := rootMove{Instance: i.ID, Operation: uuid.NewString(), Target: "thin", Size: i.RootFSSizeBytes, Image: storage.SubvolumeIdentity{UUID: uuid.NewString(), ID: "258"}}
	if err := p.saveRootMove(ctx, &i, m, m.From); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Delete(ctx, i.Name); !errors.Is(err, errRootMove) || len(r.requests) != 0 {
		t.Fatal("ordinary move was not fenced", err, r.requests)
	}
	if err := p.store.PutImportReceipt(ctx, model.ImportReceipt{InstanceID: i.ID, Phase: "importing"}); err != nil {
		t.Fatal(err)
	}
	foreign := m
	foreign.Instance = uuid.NewString()
	if err := p.saveRootMove(ctx, &i, foreign, m.From); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Delete(ctx, i.Name); err == nil || got != i || len(r.requests) != 0 {
		t.Fatal("foreign move was not fenced", err, r.requests)
	}
	if err := p.saveRootMove(ctx, &i, m, m.From); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Delete(ctx, i.Name); err != nil || got.State != model.StateDeleted || len(r.requests) != 1 || r.requests[0] != m.allocation(i, "cancel") {
		t.Fatal(got, err, r.requests)
	}
}

func TestPortableRootInterruptedImageRemoval(t *testing.T) {
	ctx := t.Context()
	p, r := rootCreateFixture(t)
	p.networkHelper = noopNetworkHelper{}
	p.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })
	image, err := os.ReadFile(p.cfg.BaseRootFSPath)
	if err != nil {
		t.Fatal(err)
	}
	m := validPortableManifest()
	m.Instance.RootFSSizeBytes = int64(len(image))
	data := portableArtifactTestStream(t, m, map[string][]byte{backupRootFSName: image})
	r.copyDisk = func() error { return nil }
	remove := storage.DeleteSubvolume
	storage.DeleteSubvolume = func(context.Context, string, storage.SubvolumeIdentity) error { return io.ErrUnexpectedEOF }
	_, _, err = p.ImportInstanceWithOptions(ctx, model.Actor{}, bytes.NewReader(data), ImportOptions{Storage: "thin"})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	i, err := p.Delete(ctx, m.Instance.Name)
	if !errors.Is(err, io.ErrUnexpectedEOF) || i.RootFSMove == "" || i.RootFSBinding.Token != r.token || len(r.requests) != 2 {
		t.Fatal(i, r.requests, err)
	}
	storage.DeleteSubvolume = remove
	got, err := p.Delete(ctx, i.Name)
	if err != nil || got.State != model.StateDeleted || got.RootFSMove != "" {
		t.Fatal(got, err)
	}
	if len(r.requests) != 3 || r.requests[2] != rootVolume(i, i.RootFSBinding).blockRequest(i.Name, "release") {
		t.Fatal("wrong claim release", r.requests)
	}
}

func TestPortableRootColdMigration(t *testing.T) {
	ctx := t.Context()
	pools := []string{"btrfs", "thin", "thick"}
	for n, source := range pools {
		t.Run(source, func(t *testing.T) {
			src, dir := volumeFixture(t)
			i, err := src.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			image := make([]byte, (n+1)*4096)
			image[1024+0x38], image[1024+0x39], image[1024+0x60] = 0x53, 0xef, 0x40
			image[len(image)-1] = 99
			i.RootFSSizeBytes = int64(len(image))
			if err := src.store.UpdateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			if source == "btrfs" {
				if err := os.MkdirAll(filepath.Dir(i.RootFSPath), 0770); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(i.RootFSPath, image, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				binding := model.RootFSBinding{Pool: source, Token: uuid.NewString()}
				if err := src.store.UpdateRootFS(ctx, &i, binding, "", i.RootFSSizeBytes); err != nil {
					t.Fatal(err)
				}
				src.vmRunner = &portableRootRunner{rootRunner: rootRunner{cleanupRunner: src.vmRunner.(cleanupRunner)}, image: image, claim: rootVolume(i, binding).blockRequest(i.Name, "copy")}
				if _, err := src.PrepareMigration(ctx, i.Name, "dest", "token"); err == nil || !strings.Contains(err.Error(), "--storage") {
					t.Fatal(err)
				}
			}
			writeVolumeFixture(t, dir, "volumes/db/data.img", "d")
			ram := filepath.Join(dir, "ram-state")
			if err := os.Mkdir(ram, 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := src.PrepareMigration(ctx, i.Name, "dest", "token", ImportOptions{Storage: "thin"}); err == nil || !strings.Contains(err.Error(), "saved RAM") {
				t.Fatal("migration accepted saved RAM", err)
			}
			if _, err := src.store.GetMigration(ctx, i.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("rejected migration left a fence", err)
			}
			if err := os.Remove(ram); err != nil {
				t.Fatal(err)
			}
			if _, err := src.PrepareMigration(ctx, i.Name, "dest", "token", ImportOptions{Storage: "thin"}); err != nil {
				t.Fatal(err)
			}
			var archive bytes.Buffer
			if _, err := src.ExportInstance(ctx, i.Name, &archive); err != nil {
				t.Fatal(err)
			}
			stream := func() io.Reader { return bytes.NewReader(archive.Bytes()) }
			if source != "btrfs" {
				tr, zr, err := newPortableArtifactTarReader(stream())
				if err != nil {
					t.Fatal(err)
				}
				defer zr.Close()
				if _, err := tr.Next(); err != nil {
					t.Fatal(err)
				}
				payload, err := io.ReadAll(tr)
				var m portableManifest
				if err != nil || json.Unmarshal(payload, &m) != nil || m.Version != managedRootVersion || !m.ManagedRoot || bytes.Contains(payload, []byte(i.RootFSBinding.Token)) || bytes.Contains(payload, []byte(vmrunner.RootClaimID(i.ID))) || bytes.Contains(payload, []byte(source)) {
					t.Fatalf("nonportable manifest: %s", payload)
				}
				if _, _, err := volumeDestination(t).ImportInstance(ctx, model.Actor{}, stream()); err == nil || !strings.Contains(err.Error(), "--storage") {
					t.Fatal(err)
				}
			}
			for _, target := range pools {
				t.Run(target, func(t *testing.T) {
					dst, runner := rootCreateFixture(t)
					r := &portableRootRunner{rootRunner: runner.rootRunner}
					dst.vmRunner = r
					leave, err := dst.payloadAdmission.Reserve(storage.Cutover{Name: i.Name, SourceID: i.ID, Token: "token", Peer: "peer"})
					if err != nil {
						t.Fatal(err)
					}
					defer leave()
					got, _, err := dst.ImportInstanceWithOptions(ctx, model.Actor{}, stream(), ImportOptions{Storage: target, MigrationPeer: "peer"})
					if err != nil {
						t.Fatal(err)
					}
					if got.ID == i.ID || got.RootFSBinding.Storage() != target || got.RootFSSizeBytes != i.RootFSSizeBytes || got.State != model.StateStopped || got.RootFSMove != "" {
						t.Fatal(got)
					}
					if target == "btrfs" {
						r.image, err = os.ReadFile(got.RootFSPath)
						if err != nil {
							t.Fatal(err)
						}
					} else if r.claim.ID != vmrunner.RootClaimID(got.ID) || r.claim.Block.Token != got.RootFSBinding.Token || got.RootFSBinding.Token != r.token {
						t.Fatal("wrong destination binding")
					}
					if !bytes.Equal(image, r.image) {
						t.Fatal("root payload changed")
					}
					checkVolumeFixture(t, filepath.Join(dst.cfg.InstancesDir(), i.Name), "volumes/db/data.img", "d")
					receipt, err := dst.store.GetImportReceipt(ctx, got.ID)
					if err != nil || receipt.Phase != "imported" || receipt.SourceInstanceID != i.ID || receipt.Token != "token" {
						t.Fatal(receipt, err)
					}
				})
			}
		})
	}
}
