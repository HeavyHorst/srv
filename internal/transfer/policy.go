package transfer

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"srv/internal/format"
)

type Limits struct {
	Rates       [4]int64
	Concurrency int
}

type Group struct {
	Read  string `json:"read"`
	Write string `json:"write"`
}

func ParseRate(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	size, ok := strings.CutSuffix(value, "/s")
	if !ok || !strings.HasSuffix(size, "B") {
		return 0, fmt.Errorf("expected bytes per second, e.g. 100MiB/s")
	}
	return format.ParseSize(size, 1)
}

func Environment() (Limits, error) {
	var l Limits
	for d, name := range [...]string{"SRV_TRANSFER_DISK_READ", "SRV_TRANSFER_DISK_WRITE", "SRV_TRANSFER_NETWORK_SEND", "SRV_TRANSFER_NETWORK_RECEIVE"} {
		n, err := ParseRate(os.Getenv(name))
		if err != nil {
			return l, fmt.Errorf("%s: %w", name, err)
		}
		l.Rates[d] = n
	}
	if v := os.Getenv("SRV_TRANSFER_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return l, fmt.Errorf("SRV_TRANSFER_CONCURRENCY must be a positive integer")
		}
		l.Concurrency = n
	}
	return l, nil
}
