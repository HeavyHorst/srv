package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

const DefaultSocket = "/run/srv-vm-runner/vm-runner.sock"
const GrantPath = "/transfer/grant-v1"

type Status struct {
	Limits Limits
	Budget Budget
}

func RunnerBudget(ctx context.Context, client *http.Client, base string, expected *Limits) (Budget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+GrantPath, nil)
	if err != nil {
		return Budget{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return Budget{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && expected != nil && *expected == (Limits{}) {
		return Budget{}, nil
	}
	var status Status
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&status) != nil || expected != nil && status.Limits != *expected || status.Limits != (Limits{}) && status.Budget.Rates == nil {
		return Budget{}, errors.New("transfer settings differ: upgrade and restart srv-vm-runner with the same SRV_TRANSFER_ settings")
	}
	if status.Budget.Rates != nil {
		status.Budget.Acquire = func(ctx context.Context, q Request) (time.Time, error) {
			data, err := json.Marshal(q)
			if err != nil {
				return time.Time{}, err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+GrantPath, bytes.NewReader(data))
			if err != nil {
				return time.Time{}, err
			}
			req.Header.Set("Content-Type", "application/json")
			start := time.Now()
			resp, err := client.Do(req)
			if err != nil {
				return time.Time{}, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				return time.Time{}, fmt.Errorf("transfer grant: %s", resp.Status)
			}
			// Subtract only time spent waiting in the runner. Transport delays
			// shorten the lease; no wall clock synchronization is required.
			wait, err := strconv.ParseInt(resp.Header.Get("Srv-Queue-Ns"), 10, 64)
			if err != nil || wait < 0 || time.Duration(wait) > time.Since(start) {
				return time.Time{}, errors.New("invalid transfer grant time")
			}
			return start.Add(time.Duration(wait)), nil
		}
	}
	return status.Budget, nil
}

// A runner outage must not silently give every backup its own host budget.
func StandaloneContext(ctx context.Context) (context.Context, error) {
	if id, _ := Identity(ctx); id != "" {
		return ctx, nil
	}
	socket := os.Getenv("SRV_VM_RUNNER_SOCKET")
	if os.Getenv("SRV_TRANSFER_STANDALONE") == "1" {
		if socket != "" {
			return nil, errors.New("cannot combine SRV_TRANSFER_STANDALONE with SRV_VM_RUNNER_SOCKET")
		}
		limits, err := Environment()
		if err != nil {
			return nil, err
		}
		scheduler, err := New(limits, nil, nil)
		if err != nil || scheduler == nil {
			return ctx, err
		}
		return scheduler.Budget.Context(ctx, ""), nil
	}
	if socket == "" {
		socket = DefaultSocket
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{IdleConnTimeout: 30 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	budget, err := RunnerBudget(probe, client, "http://runner", nil)
	if err != nil {
		return nil, fmt.Errorf("transfer scheduler unavailable (on a dedicated vault without a runner set SRV_TRANSFER_STANDALONE=1): %w", err)
	}
	return budget.Context(ctx, ""), nil
}
