package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"srv/internal/transfer"
)

type partitionedCutoverSession struct {
	*serviceTestSession
	probes  int
	unblock chan struct{}
}

func (s *partitionedCutoverSession) SendRequest(name string, reply bool, _ []byte) (bool, error) {
	if name != "keepalive@openssh.com" || !reply {
		return false, errors.New("expected heartbeat with reply")
	}
	s.probes++
	if s.probes == 3 {
		<-s.unblock
	}
	return false, nil // A negative SSH reply still proves liveness.
}

func TestTransferCutoverPartition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &partitionedCutoverSession{unblock: make(chan struct{})}
		defer close(s.unblock)
		start := time.Now()
		go watchCutover(ctx, cancel, s)
		select {
		case <-ctx.Done():
			if elapsed := time.Since(start); elapsed != 25*time.Second {
				t.Fatalf("reservation expired at %v", elapsed)
			}
		case <-time.After(26 * time.Second):
			t.Fatal("partition left admission held")
		}
	})
}

func TestTransferBudgetSharedAcrossStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Send: 1000, transfer.Receive: 2000}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		a := App{transfers: s.Budget}
		start := time.Now()
		copyStream := func(d transfer.Direction, size int, done chan time.Duration) {
			data := bytes.Repeat([]byte("x"), size)
			got, err := io.ReadAll(transfer.Reader(a.transferContext(t.Context()), bytes.NewReader(data), d, ""))
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("got %d of %d bytes: %v", len(got), size, err)
			}
			done <- time.Since(start)
		}
		sent, received := make(chan time.Duration, 2), make(chan time.Duration, 1)
		go copyStream(transfer.Send, 400, sent)
		go copyStream(transfer.Send, 600, sent)
		go copyStream(transfer.Receive, 1000, received)
		// Each direction starts with 100 ms of credit, shared by all readers.
		if got := max(<-sent, <-sent); got != 900*time.Millisecond {
			t.Errorf("send took %s", got)
		}
		if got := <-received; got != 400*time.Millisecond {
			t.Errorf("receive took %s", got)
		}
	})
}

func TestTransferRejectedMigrationChunk(t *testing.T) {
	denied := errors.New("grant denied")
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, q transfer.Request) error {
		if q.Direction != transfer.Send || q.Bytes != 4 {
			t.Errorf("charged %+v", q)
		}
		return denied
	}, "migration")
	a := App{migrationDial: (&net.Dialer{}).DialContext}
	// Even when the destination fails before reading the pipe, the producer
	// must see its own grant error and never count the rejected payload.
	input := bytes.NewBufferString("{}\n" + string(make([]byte, 32)))
	_, err := a.sendMigration(ctx, input, func(out io.Writer) error {
		m := migrationStreamMeter{out: out}
		n, err := m.Write([]byte("last"))
		if n != 0 || m.sample.Bytes != 0 {
			t.Errorf("counted rejected bytes: %d, %+v", n, m.sample)
		}
		return err
	})
	if !errors.Is(err, denied) {
		t.Fatalf("lost producer error: %v", err)
	}
}

func TestTransferBudgetCancelWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := transfer.Reader(transfer.WithBandwidth(ctx, 1), bytes.NewReader([]byte("ab")), transfer.Send, "")
		time.AfterFunc(time.Millisecond, cancel)
		got, err := io.ReadAll(r)
		if string(got) != "a" || !errors.Is(err, context.Canceled) {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}
