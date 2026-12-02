package provision

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"srv/internal/config"
	"srv/internal/model"
)

func validateNanosCreate(image config.Image, opts CreateOptions) error {
	if image.NanosReadyPort == 0 {
		return nil
	}
	if runtime.GOARCH != "amd64" {
		return errors.New("Nanos images require an x86_64 host")
	}
	if (opts.Kind != "" && opts.Kind != model.KindVM) || opts.GuestNetwork != model.GuestNetworkHost {
		return errors.New("Nanos images require an ordinary VM with --guest-network host")
	}
	if opts.RootFSSizeBytes != 0 || opts.Template != "" {
		return errors.New("Nanos images do not support custom disk sizes or templates")
	}
	return nil
}

// A TCP connection proves the configured port is accepting connections, not
// that the application is healthy. Check the same runtime before and after it.
func (p *Provisioner) waitForNanos(ctx context.Context, inst model.Instance) (model.Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, p.cfg.GuestReadyTimeout)
	defer cancel()
	runtime, err := p.instanceRuntimeIdentity(ctx, inst)
	if err != nil {
		return inst, err
	}
	addr, dial, err := NanosEndpoint(inst)
	if err != nil {
		return inst, err
	}
	for {
		conn, err := dial(ctx, "tcp4", addr)
		if err == nil {
			_ = conn.Close()
			current, runtimeErr := p.instanceRuntimeIdentity(ctx, inst)
			if runtimeErr != nil || current != runtime {
				return inst, errors.Join(errGuestExited, runtimeErr)
			}
			updated := inst
			updated.State, updated.LastError = model.StateReady, ""
			updated.UpdatedAt = time.Now().UTC()
			if err := p.store.UpdateInstanceRuntime(ctx, inst, updated); err != nil {
				return inst, err
			}
			p.recordEvent(inst.ID, "boot", "Nanos TCP port accepting connections", map[string]any{"address": addr})
			return updated, nil
		}
		select {
		case <-ctx.Done():
			return p.recordBootReportFailure(inst, errors.Join(errGuestNotReady, ctx.Err(), fmt.Errorf("probe Nanos at %s: %w", addr, err)))
		case <-time.After(time.Second):
		}
	}
}

// NanosEndpoint dials only the configured guest port, through its own TAP.
func NanosEndpoint(inst model.Instance) (string, func(context.Context, string, string) (net.Conn, error), error) {
	guest, _, err := net.ParseCIDR(inst.GuestAddr)
	if err != nil {
		return "", nil, err
	}
	host, _, err := net.ParseCIDR(inst.HostAddr)
	if err != nil {
		return "", nil, err
	}
	if guest.To4() == nil || host.To4() == nil || inst.TapDevice == "" || inst.NanosReadyPort < 1 || inst.NanosReadyPort > 65535 {
		return "", nil, errors.New("invalid Nanos guest endpoint")
	}
	addr := net.JoinHostPort(guest.String(), strconv.Itoa(inst.NanosReadyPort))
	dialer := net.Dialer{
		Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: host},
		Control: func(_, _ string, socket syscall.RawConn) error {
			var bindErr error
			if err := socket.Control(func(fd uintptr) {
				bindErr = unix.BindToDevice(int(fd), inst.TapDevice)
			}); err != nil {
				return err
			}
			return bindErr
		},
	}
	return addr, func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := rejectLocalNanosAddress(guest); err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, "tcp4", addr)
	}, nil
}

func rejectLocalNanosAddress(guest net.IP) error {
	if guest.IsLoopback() {
		return fmt.Errorf("Nanos guest IP %s is local to the host", guest)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	for _, addr := range addrs {
		if ip, ok := addr.(*net.IPNet); ok && ip.IP.Equal(guest) {
			return fmt.Errorf("Nanos guest IP %s is local to the host", guest)
		}
	}
	return nil
}
