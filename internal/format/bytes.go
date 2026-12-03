package format

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func BarWide(width int, used, total int64) string {
	if width <= 0 {
		width = 40
	}
	if total <= 0 {
		return fmt.Sprintf("[%s]", repeatBar(width, '░'))
	}
	pct := float64(used) / float64(total)
	if pct < 0 {
		pct = 0
	}
	if pct > 1 {
		pct = 1
	}
	filled := int(pct * float64(width))
	if pct > 0 && filled == 0 {
		filled = 1
	}
	return fmt.Sprintf("[%s%s]", repeatBar(filled, '█'), repeatBar(width-filled, '░'))
}

func repeatBar(n int, r rune) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = r
	}
	return string(b)
}

const (
	Byte = int64(1)
	KiB  = 1024 * Byte
	MiB  = 1024 * KiB
	GiB  = 1024 * MiB
	TiB  = 1024 * GiB
)

func BinarySize(sizeBytes int64) string {
	if sizeBytes < 1024 {
		return fmt.Sprintf("%d B", sizeBytes)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	size := float64(sizeBytes)
	unit := "B"
	for _, next := range units {
		size /= 1024
		unit = next
		if size < 1024 {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", size, unit)
}

// ParseSize reads sizes such as 512M or 64GiB. A bare number is counted in
// defaultUnit bytes.
func ParseSize(value string, defaultUnit int64) (int64, error) {
	size, err := parseSize(value, defaultUnit)
	if err == nil && size == 0 {
		return 0, errors.New("size must be positive")
	}
	return size, err
}

// ParseOptionalSize is ParseSize for a setting that zero turns off: the empty
// string and a zero in any unit, such as 0 or 0G, are 0.
func ParseOptionalSize(value string, defaultUnit int64) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	return parseSize(value, defaultUnit)
}

func parseSize(value string, defaultUnit int64) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("size cannot be empty")
	}

	idx := 0
	for idx < len(value) && value[idx] >= '0' && value[idx] <= '9' {
		idx++
	}
	if idx == 0 {
		return 0, fmt.Errorf("invalid size %q", value)
	}

	number, err := strconv.ParseInt(value[:idx], 10, 64)
	if err != nil {
		return 0, err
	}
	multiplier, ok := map[string]int64{
		"":    defaultUnit,
		"b":   1,
		"k":   1 << 10,
		"kb":  1 << 10,
		"kib": 1 << 10,
		"m":   1 << 20,
		"mb":  1 << 20,
		"mib": 1 << 20,
		"g":   1 << 30,
		"gb":  1 << 30,
		"gib": 1 << 30,
		"t":   1 << 40,
		"tb":  1 << 40,
		"tib": 1 << 40,
	}[strings.ToLower(strings.TrimSpace(value[idx:]))]
	if !ok {
		return 0, fmt.Errorf("unknown size unit %q", strings.TrimSpace(value[idx:]))
	}
	if number > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("size %q is too large", value)
	}
	return number * multiplier, nil
}
