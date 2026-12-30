package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/config"
)

// The journal caller holds the resource lock and supplies a validated set
// and local allocation receipts. No path comes from the remote request.
type haDRBD struct {
	h              *config.HA
	node           int
	set            HASet
	lvs            []haLV
	dir            string
	live           bool
	stopped        bool
	guest          *startReceipt
	drives         ramDrives
	backup         *haBackupIntent
	reference      *haReference
	beforeActivate func() error
}

func (d haDRBD) name() string { return "srv-" + d.set.ResourceID }
func (d haDRBD) path() string { return filepath.Join(d.dir, "drbd.conf") }

func (d haDRBD) endpoint(i int) string {
	n := [...]config.HANode{d.h.Data[0], d.h.Data[1], d.h.Witness}[i]
	ip := netip.MustParseAddr(n.ReplicationIP)
	family := "ipv4"
	if ip.Is6() {
		family = "ipv6"
	}
	return family + " " + netip.AddrPortFrom(ip, uint16(d.set.Nodes[i].Port)).String()
}

var drbdHostname = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func (d haDRBD) config() (string, error) {
	if d.node < 0 || d.node > 2 || !canonicalColdUUID(d.set.ResourceID) || !canonicalColdUUID(d.set.RequestID) || len(d.set.Sizes) == 0 ||
		d.node == 2 && len(d.lvs) != 0 || d.node != 2 && len(d.lvs) != len(d.set.Sizes) {
		return "", errors.New("invalid DRBD binding")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# request %s\nglobal { usage-count no; }\nresource %s {\n", d.set.RequestID, d.name())
	b.WriteString(`    protocol C;
    options {
        auto-promote no;
        quorum majority;
        on-no-quorum suspend-io;
        on-no-data-accessible suspend-io;
    }
`)
	// Kernel-initiated drbdadm callbacks select the local stanza by uname.
	// They do not inherit the runner's environment or its Tailscale name.
	host, err := os.Hostname()
	if err != nil || !drbdHostname.MatchString(host) {
		return "", errors.New("invalid local DRBD hostname")
	}
	names := [3]string{"srv0", "srv1", "srv2"}
	for i, name := range names {
		if name == host {
			names[i] = "remote-" + name
		}
	}
	// A numeric hostname otherwise parses as an address or integer.
	names[d.node] = strconv.Quote(host)
	for i, p := range d.set.Nodes {
		if len(p.Minors) != len(d.set.Sizes) {
			return "", errors.New("missing DRBD minor")
		}
		fmt.Fprintf(&b, "    on %s {\n        node-id %d;\n        address %s;\n", names[i], i, d.endpoint(i))
		for v, m := range p.Minors {
			fmt.Fprintf(&b, "        volume %d { device minor %d; ", v, m)
			switch {
			case i == 2:
				b.WriteString("disk none; }\n")
			case i == d.node:
				lv := d.lvs[v]
				if !haLVMID.MatchString(lv.UUID) || strings.ContainsAny(lv.Path, "\r\n\t \";{}#\\") {
					return "", errors.New("invalid DRBD backing receipt")
				}
				fmt.Fprintf(&b, "disk %s; meta-disk internal; disk { size %ds; } } # %s\n", lv.Path, d.set.Sizes[v]/512, lv.UUID)
			default:
				// A diskless declaration would disable the peer's bitmap.
				// Supply a deliberately unopenable placeholder instead.
				fmt.Fprintf(&b, "disk /dev/null/remote-%d; meta-disk internal; }\n", v)
			}
		}
		b.WriteString("    }\n")
	}
	fmt.Fprintf(&b, "    connection-mesh { hosts %s; }\n}\n", strings.Join(names[:], " "))
	return b.String(), nil
}

func (d haDRBD) adm(ctx context.Context, args ...string) error {
	cmd := []string{"-c", d.path()}
	_, err := blockCommand(ctx, "drbdadm", append(append(cmd, args...), d.name())...)
	return err
}

func (d haDRBD) publish() error {
	data, err := d.config()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(d.dir, ".drbd-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	// Never replace an earlier attempt, even if its contents match.
	if err := unix.Renameat2(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, d.path(), unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return syncDirectory(d.dir)
}

func (d haDRBD) free(ctx context.Context) error {
	inv, err := ReadHAInventory(ctx)
	if err != nil {
		return err
	}
	dump, err := blockCommand(ctx, "drbdadm", "dump")
	if err != nil {
		return err
	}
	if err := haConfiguredIDs(&inv, dump); err != nil {
		return err
	}
	for _, r := range inv.Resources {
		if r.Name == d.name() {
			return errors.New("DRBD resource already exists")
		}
	}
	p := d.set.Nodes[d.node]
	if slices.Contains(inv.UsedPorts, p.Port) {
		return errors.New("DRBD port in use")
	}
	for _, m := range p.Minors {
		if slices.Contains(inv.UsedMinors, m) {
			return errors.New("DRBD minor in use")
		}
	}
	return nil
}

func (d haDRBD) configure(ctx context.Context) error {
	if err := checkBlockOwner(d.dir, unix.S_IFDIR); err != nil {
		return err
	}
	if err := d.publish(); err != nil {
		return err
	}
	if d.node == 2 {
		return d.attach(ctx, true, d.up)
	}
	// A late diskless peer can briefly reset u_size and trigger a grow
	// resync between two still inconsistent disks. Negotiate it first.
	if err := d.attach(ctx, true, d.upIsolated); err != nil {
		return err
	}
	if _, err := blockCommand(ctx, "drbdsetup", "connect", d.name(), "2"); err != nil {
		return err
	}
	return haWait(ctx, 30*time.Second, d.witnessReady)
}

func (d haDRBD) witnessReady(ctx context.Context) error {
	if err := d.inspect(ctx, "initial-witness"); err != nil {
		return err
	}
	return d.freshGenerations(ctx)
}

func (d haDRBD) link(ctx context.Context) error {
	if err := d.witnessReady(ctx); err != nil {
		return err
	}
	_, err := blockCommand(ctx, "drbdsetup", "connect", d.name(), strconv.Itoa(1-d.node))
	return err
}

func (d haDRBD) recoverUp(ctx context.Context) error {
	inv, err := ReadHAInventory(ctx)
	if err != nil {
		return err
	}
	for _, r := range inv.Resources {
		if r.Name == d.name() {
			return d.inspect(ctx, "recover-up")
		}
	}
	// Only a complete inventory proves absence. Never recreate the config
	// or metadata, and require a freshly attached resource to be Secondary.
	if err := d.checkConfig(); err != nil {
		return err
	}
	if err := d.attach(ctx, false, d.up); err != nil {
		return err
	}
	return d.inspect(ctx, "attached")
}

func (d haDRBD) up(ctx context.Context) error { return d.adm(ctx, "up") }

func (d haDRBD) attach(ctx context.Context, initialize bool, activate func(context.Context) error) error {
	if err := d.adm(ctx, "-d", "up"); err != nil {
		return err
	}
	if err := (haRecord{LVs: d.lvs}).verifyLVs(ctx, d); err != nil {
		return err
	}
	pins := make([]*os.File, len(d.lvs))
	for i, lv := range d.lvs {
		pin, err := os.Open(lv.Path)
		if err != nil {
			return err
		}
		defer pin.Close()
		pins[i] = pin
		if err := checkDRBDBacking(lv, pin, initialize); err != nil {
			return err
		}
	}
	if err := d.free(ctx); err != nil {
		return err
	}
	if initialize && d.node != 2 {
		if err := d.createMetadata(ctx, pins); err != nil {
			return err
		}
		if err := d.free(ctx); err != nil {
			return err
		}
	}
	for i, pin := range pins {
		var st, current unix.Stat_t
		if unix.Fstat(int(pin.Fd()), &st) != nil || unix.Stat(d.lvs[i].Path, &current) != nil || current.Mode&unix.S_IFMT != unix.S_IFBLK || current.Rdev != st.Rdev {
			return errors.New("DRBD backing changed before attach")
		}
	}
	if d.beforeActivate != nil {
		if err := d.beforeActivate(); err != nil {
			return err
		}
	}
	return activate(ctx)
}

// drbdadm spawns drbdmeta, which opens the disk itself. Use the runner's
// live descriptors only for create-md, never in the persistent configuration.
func (d haDRBD) createMetadata(ctx context.Context, pins []*os.File) error {
	if len(pins) != len(d.lvs) || len(pins) == 0 {
		return errors.New("missing DRBD backing pins")
	}
	d.lvs = slices.Clone(d.lvs)
	for i, pin := range pins {
		d.lvs[i].Path = fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), pin.Fd())
	}
	dir, err := os.MkdirTemp(d.dir, ".create-md-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	d.dir = dir
	if err := d.publish(); err != nil {
		return err
	}
	return d.adm(ctx, "create-md")
}

// Both thin and thick allocations read as zero before create-md. Check the
// internal v09 superblock location as well as the start of the LV.
func checkDRBDBacking(lv haLV, f *os.File, initialize bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK || st.Rdev == 0 {
		return errors.New("not a block device")
	}
	size, err := unix.IoctlGetUint64(int(f.Fd()), unix.BLKGETSIZE64)
	if err != nil || size != uint64(lv.Size) {
		return errors.New("DRBD backing LV size changed")
	}
	root := fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))
	if err := lv.checkUUID(root); err != nil {
		return err
	}
	// Probe kernel holders through the pin. drbdmeta needs its own exclusive
	// open, so retain only the ordinary descriptor across the command.
	probe, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), os.O_RDONLY|unix.O_EXCL, 0)
	if err != nil {
		return err
	}
	if err := probe.Close(); err != nil {
		return err
	}
	if err := checkBlockOpeners(map[uint64]bool{st.Rdev: true}, int(f.Fd()), 0); err != nil {
		return err
	}
	if !initialize {
		return nil
	}
	var data [4096]byte
	for _, off := range []int64{0, lv.Size/4096*4096 - 4096} {
		if _, err := f.ReadAt(data[:], off); err != nil {
			return err
		}
		if data != [4096]byte{} {
			return errors.New("non-empty DRBD backing device")
		}
	}
	return nil
}

func (d haDRBD) ready(ctx context.Context) error {
	if err := d.inspect(ctx, "initial"); err != nil {
		return err
	}
	return d.freshGenerations(ctx)
}

func (d haDRBD) freshGenerations(ctx context.Context) error {
	for i := range d.lvs {
		gi, err := blockCommand(ctx, "drbdsetup", "get-gi", d.name(), strconv.Itoa(1-d.node), strconv.Itoa(i))
		if err != nil {
			return err
		}
		// UUID_JUST_CREATED, no bitmap UUID and no generation history.
		if !strings.HasPrefix(gi, "0000000000000004:0000000000000000:0000000000000000:0000000000000000:") {
			return fmt.Errorf("DRBD volume %d is not new", i)
		}
	}
	return nil
}

// Caller must durably consume the one-time authorization before entry.
func (d haDRBD) bootstrap(ctx context.Context) error {
	if d.node != d.set.Source || d.node == 2 {
		return errors.New("only source may initialize DRBD")
	}
	if err := d.ready(ctx); err != nil {
		return err
	}
	return d.adm(ctx, "primary", "--force")
}

func (d haDRBD) synced(ctx context.Context) error { return d.inspect(ctx, "synced") }

func (d haDRBD) promote(ctx context.Context, recovery bool) error {
	if d.node != d.set.Source || d.node == 2 {
		return errors.New("only owner may promote DRBD")
	}
	phase := "secondary"
	if recovery {
		phase = "recover-owner"
	}
	if err := d.inspect(ctx, phase); err != nil {
		if recovery && errors.Is(err, errAlreadyPrimary) {
			return nil
		}
		return err
	}
	if err := d.adm(ctx, "primary"); err != nil {
		return err
	}
	return d.inspect(ctx, "primary-idle")
}

func (d haDRBD) demote(ctx context.Context) error {
	if d.node != d.set.Source || d.node == 2 {
		return errors.New("only source may demote DRBD")
	}
	if err := d.inspect(ctx, "primary-idle"); err != nil {
		return err
	}
	return d.adm(ctx, "secondary")
}

func (d haDRBD) down(ctx context.Context) error {
	if err := d.inspect(ctx, "down"); err != nil {
		return err
	}
	if err := d.adm(ctx, "down"); err != nil {
		return err
	}
	if err := os.Remove(d.path()); err != nil {
		return err
	}
	return syncDirectory(d.dir)
}
