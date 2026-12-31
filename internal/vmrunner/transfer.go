package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"srv/internal/transfer"
)

const transferPath = transfer.GrantPath

func (p blockPolicy) scheduler(l transfer.Limits) (*transfer.Scheduler, error) {
	for name := range p.Groups {
		if !validName.MatchString(name) {
			return nil, fmt.Errorf("invalid io_group %q", name)
		}
	}
	if err := p.validateAliases(); err != nil {
		return nil, err
	}
	poolGroups := map[string]string{}
	for name, opt := range p.Options {
		if opt.Group != "" {
			poolGroups[name] = opt.Group
		}
	}
	return transfer.New(l, p.Groups, poolGroups)
}

func (p blockPolicy) validateAliases() error {
	for name, opt := range p.Options {
		target, err := p.target(BlockVolume{Storage: name})
		if err != nil {
			return fmt.Errorf("pool_options.%s: %w", name, err)
		}
		thin := strings.Contains(target, "/")
		if thin && opt.MinVG != 0 || !thin && (opt.MinData != 0 || opt.MinMetadata != 0) {
			return fmt.Errorf("pool_options.%s: minimum does not apply to %s", name, target)
		}
	}
	aliases := map[string]poolOptions{}
	for name, target := range p.Pools {
		opt := p.Options[name]
		if opt.Group == "" {
			opt.Group = "default"
		}
		prior, ok := aliases[target]
		if ok && prior.Group != opt.Group {
			return fmt.Errorf("conflicting io_groups for %s", target)
		}
		if ok && (prior.MinVG != opt.MinVG || prior.MinData != opt.MinData || prior.MinMetadata != opt.MinMetadata) {
			return fmt.Errorf("conflicting pool minima for %s", target)
		}
		if opt.Incremental == nil {
			opt.Incremental = prior.Incremental
		} else if prior.Incremental != nil && *prior.Incremental != *opt.Incremental {
			return fmt.Errorf("conflicting incremental_backup for %s", target)
		}
		aliases[target] = opt
	}
	return nil
}

func (s *Server) configureTransfers() error {
	l, err := transfer.Environment()
	if err != nil {
		return err
	}
	p, err := readBlockPolicy()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.limits = l
	s.transfers, err = p.scheduler(l)
	return err
}

// Propagate the service job across the Unix socket so its disk and network
// work use one slot. The runner alone chooses the host and pool limits.
type transferTransport struct{ *http.Transport }

func (t transferTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if id, p := transfer.Identity(r.Context()); id != "" && r.URL.Path != transferPath {
		r = r.Clone(r.Context())
		r.Header.Set("Srv-Transfer-Job", id)
		r.Header.Set("Srv-Transfer-Priority", strconv.Itoa(int(p)))
	}
	return t.Transport.RoundTrip(r)
}

func (s *Server) withTransfers(next http.Handler) http.Handler {
	if s.transfers == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != transferPath {
			ctx := s.transfers.Budget.Context(r.Context(), r.Header.Get("Srv-Transfer-Job"))
			if v, err := strconv.ParseUint(r.Header.Get("Srv-Transfer-Priority"), 10, 8); err == nil && v <= uint64(transfer.Backup) {
				ctx = transfer.WithPriority(ctx, transfer.Priority(v))
			}
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		status := transfer.Status{Limits: s.limits}
		if s.transfers != nil {
			status.Budget = s.transfers.Budget
		}
		_ = json.NewEncoder(w).Encode(status)
		return
	}
	var q transfer.Request
	if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&q) != nil {
		respondError(w, 400, errors.New("invalid transfer request"))
		return
	}
	if s.transfers == nil {
		respondError(w, 409, errors.New("transfer policy changed; restart srv"))
		return
	}
	start := time.Now()
	issued, err := s.transfers.Acquire(r.Context(), q)
	if err != nil {
		respondError(w, 400, err)
		return
	}
	w.Header().Set("Srv-Queue-Ns", strconv.FormatInt(issued.Sub(start).Nanoseconds(), 10))
	w.WriteHeader(http.StatusNoContent)
}

func (c *Client) TransferBudget(ctx context.Context, expected *transfer.Limits) (transfer.Budget, error) {
	return transfer.RunnerBudget(ctx, c.httpClient, c.baseURL, expected)
}
