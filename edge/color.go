package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

// ColorConfig is the per-channel grading configuration (shared schema type).
type ColorConfig = control.ColorConfig

const (
	defaultColorBitrateKbps = 12000
	minColorBitrateKbps     = 1000
	maxColorBitrateKbps     = 50000
	maxLUTBytes             = 20 << 20
)

// defaultColor returns the neutral grading configuration (grading disabled = passthrough).
func defaultColor() ColorConfig {
	return ColorConfig{Encoder: "auto", BitrateKbps: defaultColorBitrateKbps, Contrast: 1, Saturation: 1, Gamma: 1}
}

// colorOf returns the channel's grading config with defaults filled in.
func colorOf(ch ChannelConfig) ColorConfig {
	if ch.Color == nil {
		return defaultColor()
	}
	c := *ch.Color
	if c.Encoder == "" {
		c.Encoder = "auto"
	}
	if c.BitrateKbps == 0 {
		c.BitrateKbps = defaultColorBitrateKbps
	}
	return c
}

// decodeColorPatch applies a (possibly partial) JSON color object on top of base.
// Omitted numeric fields keep their base value, so 0 stays distinguishable from "unset".
func decodeColorPatch(base ColorConfig, body []byte) (ColorConfig, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return base, fmt.Errorf("invalid JSON: %v", err)
	}
	if raw == nil {
		return base, errors.New("body must be a JSON object")
	}
	if inner, ok := raw["color"]; ok && len(raw) == 1 {
		return decodeColorPatch(base, inner)
	}
	out := base
	for k, v := range raw {
		var err error
		isNull := string(v) == "null"
		num := func(dst *float64) {
			if !isNull {
				err = json.Unmarshal(v, dst)
			}
		}
		switch k {
		case "enabled":
			err = json.Unmarshal(v, &out.Enabled)
		case "bypass":
			err = json.Unmarshal(v, &out.Bypass)
		case "lut":
			if isNull {
				out.LUT = ""
			} else {
				err = json.Unmarshal(v, &out.LUT)
			}
		case "encoder":
			err = json.Unmarshal(v, &out.Encoder)
		case "bitrate_kbps":
			err = json.Unmarshal(v, &out.BitrateKbps)
		case "brightness":
			num(&out.Brightness)
		case "contrast":
			num(&out.Contrast)
		case "saturation":
			num(&out.Saturation)
		case "gamma":
			num(&out.Gamma)
		case "temperature":
			num(&out.Temperature)
		case "tint":
			num(&out.Tint)
		case "lift_r":
			num(&out.LiftR)
		case "lift_g":
			num(&out.LiftG)
		case "lift_b":
			num(&out.LiftB)
		case "gamma_r":
			num(&out.GammaR)
		case "gamma_g":
			num(&out.GammaG)
		case "gamma_b":
			num(&out.GammaB)
		case "gain_r":
			num(&out.GainR)
		case "gain_g":
			num(&out.GainG)
		case "gain_b":
			num(&out.GainB)
		}
		if err != nil {
			return base, fmt.Errorf("%s: %v", k, err)
		}
	}
	out.LUT = strings.TrimSpace(out.LUT)
	out.Encoder = strings.ToLower(strings.TrimSpace(out.Encoder))
	if out.Encoder == "" {
		out.Encoder = "auto"
	}
	if out.BitrateKbps == 0 {
		out.BitrateKbps = defaultColorBitrateKbps
	}
	return out, nil
}

func inRange(name string, v, lo, hi float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < lo || v > hi {
		return fmt.Errorf("%s %g is out of range (%g..%g)", name, v, lo, hi)
	}
	return nil
}

// validateColor checks ranges and that a referenced LUT exists in lutDir (when lutDir != "").
func validateColor(c ColorConfig, lutDir string) error {
	switch c.Encoder {
	case "", "auto", "vaapi", "nvenc", "videotoolbox", "x264":
	default:
		return fmt.Errorf("encoder %q must be auto, vaapi, nvenc, videotoolbox or x264", c.Encoder)
	}
	if c.BitrateKbps != 0 && (c.BitrateKbps < minColorBitrateKbps || c.BitrateKbps > maxColorBitrateKbps) {
		return fmt.Errorf("bitrate_kbps %d must be %d-%d", c.BitrateKbps, minColorBitrateKbps, maxColorBitrateKbps)
	}
	type chk struct {
		n       string
		v, l, h float64
	}
	for _, f := range []chk{
		{"brightness", c.Brightness, -1, 1},
		{"contrast", c.Contrast, 0, 3},
		{"saturation", c.Saturation, 0, 3},
		{"gamma", c.Gamma, 0.1, 10},
		{"temperature", c.Temperature, -1, 1},
		{"tint", c.Tint, -1, 1},
		{"lift_r", c.LiftR, -1, 1}, {"lift_g", c.LiftG, -1, 1}, {"lift_b", c.LiftB, -1, 1},
		{"gamma_r", c.GammaR, -1, 1}, {"gamma_g", c.GammaG, -1, 1}, {"gamma_b", c.GammaB, -1, 1},
		{"gain_r", c.GainR, -1, 1}, {"gain_g", c.GainG, -1, 1}, {"gain_b", c.GainB, -1, 1},
	} {
		if err := inRange(f.n, f.v, f.l, f.h); err != nil {
			return err
		}
	}
	if c.LUT != "" {
		if !validLUTName(c.LUT) {
			return fmt.Errorf("lut %q is not a valid .cube file name", c.LUT)
		}
		if lutDir != "" {
			if fi, err := os.Stat(filepath.Join(lutDir, c.LUT)); err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("lut %q not found; upload it first", c.LUT)
			}
		}
	}
	return nil
}

// restartKey is the part of the grading config whose change requires restarting the grading ffmpeg.
func restartKey(c ColorConfig) string {
	return fmt.Sprintf("%v|%s|%s|%d", c.Enabled, c.LUT, c.Encoder, c.BitrateKbps)
}

func clamp1(v float64) float64 { return math.Max(-1, math.Min(1, v)) }

// balanceValues maps lift/gamma/gain plus temperature/tint into ffmpeg colorbalance values.
// temperature > 0 warms (red up, blue down); tint > 0 shifts towards magenta (green down).
func balanceValues(c ColorConfig) map[string]float64 {
	tr := 0.3*c.Temperature + 0.15*c.Tint
	tb := -0.3*c.Temperature + 0.15*c.Tint
	tg := -0.3 * c.Tint
	r := func(v float64) float64 { return math.Round(clamp1(v)*1000) / 1000 }
	return map[string]float64{
		"rs": r(c.LiftR + tr), "gs": r(c.LiftG + tg), "bs": r(c.LiftB + tb),
		"rm": r(c.GammaR + tr), "gm": r(c.GammaG + tg), "bm": r(c.GammaB + tb),
		"rh": r(c.GainR + tr), "gh": r(c.GainG + tg), "bh": r(c.GainB + tb),
	}
}

// ---- LUT storage ----

var lutNameRe = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9 ._+()-]{0,119}\\.cube$")

// validLUTName reports whether name is a safe bare .cube filename (no directories, no traversal).
func validLUTName(name string) bool {
	if name == "" || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") || strings.ContainsRune(name, 0) {
		return false
	}
	if !strings.HasSuffix(strings.ToLower(name), ".cube") {
		return false
	}
	return lutNameRe.MatchString(name)
}

// LUTInfo describes one uploaded .cube file.
type LUTInfo struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

func (s *Supervisor) lutDir() string {
	return filepath.Join(filepath.Dir(s.cfgPath), "luts")
}

func listLUTs(dir string) ([]LUTInfo, error) {
	out := []LUTInfo{}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.IsDir() || !validLUTName(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, LUTInfo{Name: e.Name(), Size: fi.Size(), Modified: fi.ModTime().UTC().Format(time.RFC3339)})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// checkCube sanity-checks that data looks like a .cube LUT.
func checkCube(data []byte) error {
	if len(data) == 0 {
		return errors.New("empty file")
	}
	txt := string(data)
	if strings.ContainsRune(txt, 0) {
		return errors.New("not a .cube LUT (binary data)")
	}
	for _, line := range strings.Split(txt, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && (f[0] == "LUT_3D_SIZE" || f[0] == "LUT_1D_SIZE") {
			return nil
		}
	}
	return errors.New("not a .cube LUT (missing LUT_3D_SIZE / LUT_1D_SIZE)")
}

func writeFileAtomic(dir, name string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return err
	}
	tn := tmp.Name()
	defer os.Remove(tn)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tn, perm); err != nil {
		return err
	}
	return os.Rename(tn, filepath.Join(dir, name))
}
