package main

import (
	"math"
	"runtime/debug"
	"testing"
)

func TestGoMemoryLimit(t *testing.T) {
	const mib, gib = int64(1) << 20, int64(1) << 30
	for _, c := range []struct {
		name      string
		setting   string
		container int64
		env       string
		want      int64
		wantErr   bool
	}{
		{name: "auto takes 85 percent of the container's limit", setting: "auto", container: 512 * mib, want: 512 * mib / 100 * 85},
		{name: "nothing set is auto", container: 2 * gib, want: 2 * gib / 100 * 85},
		{name: "a large limit does not overflow", container: math.MaxInt64 / 2, want: math.MaxInt64 / 2 / 100 * 85},
		{name: "no container limit changes nothing", setting: "auto", container: 0, want: 0},
		{name: "GOMEMLIMIT already set is left alone", setting: "auto", container: 512 * mib, env: "400MiB", want: 0},
		{name: "off changes nothing", setting: "off", container: 512 * mib, want: 0},
		{name: "OFF in any case", setting: " Off ", container: 512 * mib, want: 0},
		{name: "a size overrides the container's limit", setting: "1536MiB", container: 512 * mib, want: 1536 * mib},
		{name: "a size works without a container limit", setting: "2GiB", want: 2 * gib},
		{name: "a size overrides GOMEMLIMIT", setting: "1GiB", env: "400MiB", want: gib},
		{name: "plain bytes", setting: "1048576", want: mib},
		{name: "bytes with the unit", setting: "1048576B", want: mib},
		{name: "kibibytes", setting: "2048KiB", want: 2 * mib},
		{name: "zero is refused", setting: "0", wantErr: true},
		{name: "a negative size is refused", setting: "-1GiB", wantErr: true},
		{name: "a negative size that wraps to a positive one is refused", setting: "-16777215TiB", wantErr: true},
		{name: "the same in bytes with a smaller unit", setting: "-18014398509481983KiB", wantErr: true},
		{name: "the largest size that fits", setting: "4194304TiB", want: 1 << 62},
		{name: "a word is refused", setting: "plenty", wantErr: true},
		{name: "a percentage is refused", setting: "85%", wantErr: true},
		{name: "a size past int64 is refused", setting: "9999999999TiB", wantErr: true},
	} {
		got, err := goMemoryLimit(c.setting, c.container, c.env)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%s: goMemoryLimit(%q, %d, %q) = %d, %v; want %d, error %v", c.name, c.setting, c.container, c.env, got, err, c.want, c.wantErr)
		}
	}
}

func TestApplyGoMemoryLimit(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	before := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(before)
	const mib = int64(1) << 20

	if note, err := applyGoMemoryLimit("auto", 0); err != nil || note != "" || debug.SetMemoryLimit(-1) != before {
		t.Errorf("no container limit: note %q, error %v, limit %d (was %d)", note, err, debug.SetMemoryLimit(-1), before)
	}
	if note, err := applyGoMemoryLimit("off", 512*mib); err != nil || note != "" || debug.SetMemoryLimit(-1) != before {
		t.Errorf("off: note %q, error %v, limit %d (was %d)", note, err, debug.SetMemoryLimit(-1), before)
	}
	if _, err := applyGoMemoryLimit("plenty", 512*mib); err == nil || debug.SetMemoryLimit(-1) != before {
		t.Errorf("a bad setting: error %v, limit %d (was %d)", err, debug.SetMemoryLimit(-1), before)
	}
	note, err := applyGoMemoryLimit("auto", 512*mib)
	if want := 512 * mib / 100 * 85; err != nil || debug.SetMemoryLimit(-1) != want {
		t.Errorf("auto under 512 MiB: error %v, limit %d, want %d", err, debug.SetMemoryLimit(-1), want)
	}
	if want := "Go memory limit 435 MiB (the container's limit is 512 MiB)"; note != want {
		t.Errorf("note %q, want %q", note, want)
	}
}
