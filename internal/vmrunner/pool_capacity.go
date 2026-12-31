package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Keep the VG separate: space outside a thin pool cannot pay for mappings.
type VGCapacity struct {
	UUID                              string
	Extent, TotalExtents, FreeExtents int64
}

type PoolSpace struct {
	Bytes, FreeBytes int64
	UsedPercent      float64
}

type ThinCapacity struct {
	VGUUID, UUID, MetadataUUID         string
	Chunk                              int64
	Data, Metadata                     PoolSpace
	Active, Writable, Healthy, Zeroing bool
}

func (g VGCapacity) valid() bool {
	return haLVMID.MatchString(g.UUID) && g.Extent > 0 && g.TotalExtents > 0 && g.TotalExtents <= math.MaxInt64/g.Extent && g.FreeExtents >= 0 && g.FreeExtents <= g.TotalExtents
}

func (p *ThinCapacity) validFor(g VGCapacity) bool {
	if p == nil {
		return true
	}
	if p.VGUUID != g.UUID || !haLVMID.MatchString(p.UUID) || !haLVMID.MatchString(p.MetadataUUID) || p.UUID == p.MetadataUUID || p.Chunk < 65536 || p.Chunk%65536 != 0 || p.Chunk > 1<<30 {
		return false
	}
	for _, space := range []PoolSpace{p.Data, p.Metadata} {
		if space.Bytes <= 0 || space.FreeBytes < 0 || space.FreeBytes > space.Bytes || !(space.UsedPercent >= 0 && space.UsedPercent <= 100) {
			return false
		}
	}
	_, err := p.available()
	return err == nil
}

func readVG(ctx context.Context, vg string) (VGCapacity, error) {
	report, err := blockCommand(ctx, "lvm", "vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "vg_extent_size,vg_free_count,vg_extent_count,vg_uuid", vg)
	if err != nil {
		return VGCapacity{}, err
	}
	f := strings.Split(report, ":")
	if len(f) != 4 || strings.ContainsAny(report, "\r\n") || strings.TrimSpace(f[3]) == "" {
		return VGCapacity{}, errors.New("invalid VG report")
	}
	extent, e1 := strconv.ParseInt(strings.TrimSpace(f[0]), 10, 64)
	free, e2 := strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64)
	total, e3 := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || extent <= 0 || total <= 0 || free < 0 || free > total || total > math.MaxInt64/extent {
		return VGCapacity{}, errors.New("invalid VG capacity")
	}
	return VGCapacity{strings.TrimSpace(f[3]), extent, total, free}, nil
}

func vgCapacity(ctx context.Context, vg string) (int64, int64, error) {
	g, err := readVG(ctx, vg)
	return g.Extent, g.FreeExtents, err
}

// LVM rounds percentages to two decimals. Keep the existing 0.01 point
// guard and count only whole units. Metadata cost is an estimate per chunk.
const mappingBytes = 64

func readThin(ctx context.Context, target string) (ThinCapacity, error) {
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "vg_uuid,lv_uuid,metadata_lv_uuid,lv_name,lv_attr,data_percent,metadata_percent,chunk_size,lv_size,lv_metadata_size", target)
	if err != nil {
		return ThinCapacity{}, err
	}
	return parseThinCapacity(target, report)
}

func parseThinCapacity(target, report string) (ThinCapacity, error) {
	f := strings.Split(report, ":")
	_, name, _ := strings.Cut(target, "/")
	if len(f) != 10 || strings.ContainsAny(report, "\r\n") || strings.TrimSpace(f[0]) == "" || strings.TrimSpace(f[1]) == "" || strings.TrimSpace(f[2]) == "" || f[3] != name || len(f[4]) != 10 || f[4][0] != 't' {
		return ThinCapacity{}, errors.New("invalid thin pool report")
	}
	chunk, err := strconv.ParseInt(f[7], 10, 64)
	if err != nil || chunk < 65536 || chunk%65536 != 0 || chunk > 1<<30 {
		return ThinCapacity{}, errors.New("invalid thin chunk size")
	}
	a := f[4]
	p := ThinCapacity{VGUUID: f[0], UUID: f[1], MetadataUUID: f[2], Chunk: chunk, Active: a[4] == 'a', Writable: a[1] == 'w', Healthy: a[8] == '-', Zeroing: a[7] == 'z'}
	for i, s := range []*PoolSpace{&p.Data, &p.Metadata} {
		size, e1 := strconv.ParseInt(f[8+i], 10, 64)
		used, e2 := strconv.ParseFloat(f[5+i], 64)
		if e1 != nil || e2 != nil || size <= 0 || !(used >= 0 && used <= 100) {
			return p, errors.New("invalid thin pool data or metadata capacity")
		}
		unit := [2]int64{chunk, mappingBytes}[i]
		free := int64(float64(size/unit) * max(0, 99.99-used) / 100)
		*s = PoolSpace{size, free * unit, used}
	}
	return p, nil
}

func (p ThinCapacity) backup(target string) (thinPool, error) {
	if !p.Active || !p.Zeroing {
		return thinPool{}, errors.New("invalid thin backup pool")
	}
	return thinPool{
		chunk: p.Chunk, uuid: "LVM-" + strings.ReplaceAll(p.VGUUID+p.UUID, "-", ""),
		metadataUUID: "LVM-" + strings.ReplaceAll(p.VGUUID+p.MetadataUUID, "-", ""),
		mapper:       strings.ReplaceAll(strings.ReplaceAll(target, "-", "--"), "/", "-"),
		pressure:     !p.Writable || !p.Healthy || p.Data.UsedPercent >= 90 || p.Metadata.UsedPercent >= 90,
	}, nil
}

// UnsafeReason gives the first failed health check without exposing LVM output.
func (p ThinCapacity) UnsafeReason() string {
	switch {
	case !p.Active:
		return "inactive"
	case !p.Writable:
		return "read-only"
	case !p.Healthy:
		return "unhealthy"
	case !p.Zeroing:
		return "zeroing disabled"
	}
	return ""
}

func (p ThinCapacity) available() (int64, error) {
	if p.UnsafeReason() != "" {
		return 0, errors.New("thin pool must be writable, active and healthy with zeroing enabled")
	}
	return min(p.Data.FreeBytes/p.Chunk, p.Metadata.FreeBytes/mappingBytes) * p.Chunk, nil
}

// One observation, never reused for a later admission or after a mutation.
type poolSample struct {
	Target     string
	Measured   time.Time
	VG         VGCapacity
	Thin       *ThinCapacity
	Unit, Free int64
}

func samplePool(ctx context.Context, target string, groups map[string]VGCapacity) (poolSample, error) {
	s := poolSample{Target: target, Measured: time.Now()}
	vg, _, thin := strings.Cut(target, "/")
	g, ok := groups[vg]
	if !ok {
		var err error
		g, err = readVG(ctx, vg)
		if err != nil {
			return s, err
		}
		if groups != nil {
			groups[vg] = g
		}
	}
	s.VG = g
	if !thin {
		s.Free, s.Unit = g.FreeExtents*g.Extent, g.Extent
		return s, nil
	}
	p, err := readThin(ctx, target)
	s.Thin = &p
	if err != nil {
		return s, err
	}
	if p.VGUUID != g.UUID {
		return s, fmt.Errorf("VG identity changed for %s", target)
	}
	free, err := p.available()
	if err != nil {
		return s, err
	}
	gcd, rem := g.Extent, p.Chunk
	for rem != 0 {
		gcd, rem = rem, gcd%rem
	}
	if g.Extent/gcd > math.MaxInt64/p.Chunk {
		return s, errors.New("invalid thin allocation unit")
	}
	s.Unit = g.Extent / gcd * p.Chunk
	s.Free = free / s.Unit * s.Unit
	return s, nil
}
