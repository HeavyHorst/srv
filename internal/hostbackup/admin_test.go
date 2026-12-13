package hostbackup

import (
	"io"
	"slices"
	"strings"
	"testing"
)

func TestAdminBackupRoles(t *testing.T) {
	id, hash := "20261213T142055.291852377Z", strings.Repeat("a", 64)
	source := []string{"admin-source", "--hook", "/dump", "/state", "/data", "admin", "vault"}
	recovery := []string{"admin-recovery", "/archive", "/scratch"}
	maintenance := []string{"admin-maintenance", "--keep-monthly", "2", "/archive", "/scratch"}
	for _, tc := range []struct{ config, request, want []string }{
		{source, []string{"status"}, []string{"status", "/state"}},
		{source, []string{"run"}, append([]string{"run"}, source[1:]...)},
		{recovery, []string{"list"}, []string{"list", "/archive"}},
		{recovery, []string{"verify", id, hash}, []string{"verify", "/archive", id, hash}},
		{recovery, []string{"restore-test", id, hash}, []string{"restore-test", "/archive", id, hash, "/scratch"}},
		{recovery, []string{"export-vm", id, hash, "demo"}, []string{"export-vm", "/archive", id, hash, "/scratch", "demo"}},
		{maintenance, []string{"maintain"}, append([]string{"maintain"}, maintenance[1:]...)},
		{maintenance, []string{"maintain", "--apply"}, append([]string{"maintain", "--apply"}, maintenance[1:]...)},
	} {
		for _, cfg := range [][]string{source, recovery, maintenance} {
			got, err := forcedCommand(cfg, tc.request)
			if cfg[0] != tc.config[0] {
				if err == nil {
					t.Errorf("%v accepted by %s", tc.request, cfg[0])
				}
			} else if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("%v: got %v, %v", tc.request, got, err)
			}
		}
	}
	for _, bad := range []string{"", "store /tmp", "run --hook /other", "maintain --keep-daily 1", "list /other", "export-vm " + id + " " + hash + " ../demo", "verify " + id + " bad", "restore " + id + " " + hash + " /tmp"} {
		t.Setenv("SSH_ORIGINAL_COMMAND", bad)
		for _, cfg := range [][]string{source, recovery, maintenance} {
			if err := Run(t.Context(), cfg, nil, io.Discard); err == nil {
				t.Errorf("accepted %q", bad)
			}
		}
	}
}
