// Package lifecycle shares the fast and nightly Hegel profiles across tests.
package lifecycle

import (
	"os"
	"strconv"
	"testing"

	"hegel.dev/go/hegel"
)

func Profile(t *testing.T, cases, limit, nightlyLimit int) (int, []hegel.Option) {
	t.Helper()
	raw, nightly := os.LookupEnv("SRV_LIFECYCLE_SEED")
	if !nightly {
		return limit, []hegel.Option{hegel.WithTestCases(cases), hegel.WithDerandomize(true)}
	}
	seed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("invalid SRV_LIFECYCLE_SEED: %v", err)
	}
	t.Logf("SRV_LIFECYCLE_SEED=%d (500 cases, limit %d)", seed, nightlyLimit)
	return nightlyLimit, []hegel.Option{
		hegel.WithTestCases(500), hegel.WithSeed(seed), hegel.WithDatabase(""),
		hegel.WithStatistics(true), hegel.WithReproductionBlob(true),
	}
}
