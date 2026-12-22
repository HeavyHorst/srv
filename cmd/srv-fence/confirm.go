package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"srv/internal/fence"
)

type receipt struct {
	Step string `json:"step"`
}

func (c config) confirm(ctx context.Context, name, id string, promote bool, setupTimeout time.Duration) (receipt, error) {
	u, err := uuid.Parse(id)
	if !assetID.MatchString(name) || err != nil || u == uuid.Nil || u.String() != id {
		return receipt{}, errors.New("expected VM name and canonical operation UUID")
	}
	pin := strings.TrimSpace(c.HostKey)
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(pin))
	if err != nil || len(options) != 0 || len(rest) != 0 || strings.ContainsAny(pin, "\r\n") || c.Address == "" {
		return receipt{}, errors.New("expected address and a single pinned SSH host_key")
	}
	setup, cancelSetup := context.WithTimeout(ctx, setupTimeout)
	defer cancelSetup()
	raw, err := (&net.Dialer{}).DialContext(setup, "tcp", c.Address)
	if err != nil {
		return receipt{}, errors.New("cannot connect to takeover target")
	}
	defer raw.Close()
	stopSetup := context.AfterFunc(setup, func() { raw.Close() })
	defer stopSetup()
	conn, chans, reqs, err := ssh.NewClientConn(raw, c.Address, &ssh.ClientConfig{
		User: "srv-fence", HostKeyCallback: ssh.FixedHostKey(key),
	})
	if err != nil {
		return receipt{}, errors.New("SSH handshake or host key verification failed")
	}
	client := ssh.NewClient(conn, chans, reqs)
	defer client.Close()
	command, step := "ha takeover "+name+" --", "proof_checked"
	if promote {
		command += "takeover-"
		step = "owned"
	}
	var ch fence.Challenge
	if err := exchange(client, command+"challenge "+id, nil, &ch); err != nil || !stopSetup() {
		return receipt{}, errors.New("failed to obtain takeover challenge")
	}
	// The server issues the challenge only after its own preflight checks.
	// Charge probe and confirmation to that window, not the setup timeout.
	now := time.Now()
	age := float64(now.UnixNano())/1e9 - ch.IssuedUnix
	if ch.Promote != promote || ch.Asset != c.Asset || ch.Name != name || ch.OperationID != id || ch.Nonce == "" ||
		ch.ResourceID == "" || ch.InstanceID == "" || ch.Source == "" || ch.Target == "" || ch.Source == ch.Target ||
		ch.BootID == "" || ch.Topology == "" || ch.ConfigHash == "" || ch.Generation < 1 || ch.NextGeneration != ch.Generation+1 ||
		age < 0 || age >= 30 {
		return receipt{}, errors.New("invalid or expired takeover challenge")
	}
	ctx, cancel := context.WithDeadline(ctx, now.Add(time.Duration((30-age)*1e9)))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	obs, err := c.check(ctx, "off", false, ch.IssuedUnix)
	if err != nil {
		return receipt{}, err
	}
	if float64(time.Now().UnixNano())/1e9-ch.IssuedUnix >= 30 {
		return receipt{}, errors.New("takeover challenge expired during probe")
	}
	proof, err := json.Marshal(fence.Proof{Challenge: ch, Observation: obs})
	if err != nil {
		return receipt{}, errors.New("cannot encode takeover proof")
	}
	var result receipt
	if exchange(client, command+"confirm "+id, bytes.NewReader(proof), &result) != nil || result.Step != step {
		return receipt{}, errors.New("takeover proof not acknowledged; check operation status, do not retry")
	}
	return result, nil
}

func exchange(client *ssh.Client, command string, input io.Reader, result any) error {
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	var output probeOutput
	session.Stdin, session.Stdout = input, &output
	if err := session.Run(command); err != nil {
		return err
	}
	return json.Unmarshal(output.buf.Bytes(), result, json.RejectUnknownMembers(true))
}
