package vmrunner

import (
	"math"
	"testing"
	"time"
)

func TestFullVerifyAge(t *testing.T) {
	p := blockPolicy{Options: map[string]poolOptions{"fast": {MaxAge: verifyInterval(4 * time.Hour)}, "slow": {MaxAge: verifyInterval(72 * time.Hour)}}}
	if age := p.verifyAge(); age != 168*time.Hour {
		t.Fatal(age)
	}
	p.MaxAge = verifyInterval(24 * time.Hour)
	for _, tt := range []struct {
		pools []string
		hours int
	}{{[]string{"slow"}, 72}, {[]string{"slow", ""}, 24}, {[]string{"fast", "slow", ""}, 4}} {
		if age := p.verifyAge(tt.pools...); age != time.Duration(tt.hours)*time.Hour {
			t.Fatal(tt, age)
		}
	}
}

func TestMigrationIndexReservation(t *testing.T) {
	p := MigrationPlan{Parts: []MigrationPart{{Size: 4<<20 + 512}, {ID: "db", Size: 512}}}
	size := MigrationSpan(p.Parts[0].Size) + MigrationSpan(512)
	if got, err := packSpace(size, p.Geometry(), true); err != nil || got != size*2+192 {
		t.Fatal(got, err)
	}
	if _, err := packSpace(math.MaxInt64, p.Geometry(), false); err == nil {
		t.Fatal("accepted overflow")
	}
}
