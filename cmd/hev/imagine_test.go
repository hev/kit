package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/termimg"
)

const hevImagineHelperEnv = "HEV_CMD_IMAGINE_HELPER"

// TestHevImagineHelperProcess is the fake generator `hev imagine` runs.
func TestHevImagineHelperProcess(t *testing.T) {
	if os.Getenv(hevImagineHelperEnv) == "" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	n := 1
	for i, a := range args {
		if a == "--n" && i+1 < len(args) {
			fmt.Sscanf(args[i+1], "%d", &n)
		}
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("out-%d.png", i)
		_ = os.WriteFile(name, colorPNG(16, 16), 0o600)
		fmt.Println(name)
	}
	os.Exit(0)
}

func colorPNG(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 16), uint8(y * 16), 200, 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func fakeTTY(t *testing.T, tty bool) {
	t.Helper()
	prev := writerIsTTY
	writerIsTTY = func(io.Writer) bool { return tty }
	t.Cleanup(func() { writerIsTTY = prev })
}

func imageEnv(t *testing.T, proto string) {
	t.Helper()
	t.Setenv(termimg.EnvVar, proto)
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
}

func runImagineCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newImagineCommand()
	var out, errb bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestHevImagineCLIRendersOnTTYOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, "none.toml"))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(hevImagineHelperEnv, "1")
	t.Setenv("HEV_IMAGINE_CMD", fmt.Sprintf("'%s' -test.run=^TestHevImagineHelperProcess$ --", exe))
	dir := t.TempDir()
	t.Chdir(dir)

	// Kept: a TTY renders the images, then their paths.
	fakeTTY(t, true)
	imageEnv(t, "halfblock")
	out, err := runImagineCLI(t, "a cozy alpine cabin", "--n", "2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "▀") || !strings.Contains(out, "out-0.png") || !strings.Contains(out, "out-1.png") {
		t.Fatalf("tty output:\n%s", out)
	}
	imageEnv(t, "kitty")
	out, _ = runImagineCLI(t, "a cabin")
	if !strings.Contains(out, "\x1b_Ga=T") || !strings.ContainsRune(out, termimg.Placeholder) {
		t.Fatal("kitty output uploads then places")
	}

	// Refused: piped stdout, --no-render and protocol off print bare paths.
	for name, setup := range map[string]func() []string{
		"non-tty":   func() []string { fakeTTY(t, false); imageEnv(t, "kitty"); return nil },
		"no-render": func() []string { fakeTTY(t, true); imageEnv(t, "halfblock"); return []string{"--no-render"} },
		"off":       func() []string { fakeTTY(t, true); imageEnv(t, "off"); return nil },
	} {
		extra := setup()
		out, err := runImagineCLI(t, append([]string{"a cabin"}, extra...)...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := strings.TrimSpace(out)
		if strings.Contains(out, "\x1b") || strings.Contains(got, "\n") || mustEval(t, filepath.Dir(got)) != mustEval(t, dir) || filepath.Base(got) != "out-0.png" {
			t.Fatalf("%s: want just the path, got %q", name, out)
		}
	}

	// Refused: bad flags and empty prompts never reach the generator.
	for _, args := range [][]string{{"x", "--n", "9"}, {" "}, {"x", "--timeout", "0s"}, {"x", "--aspect", "wide"}} {
		if _, err := runImagineCLI(t, args...); err == nil {
			t.Fatalf("%v must fail", args)
		}
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestEvidenceShowInlineImagesRule(t *testing.T) {
	home := evidenceHome(t)
	shot := filepath.Join(home, "shot.png")
	_ = os.WriteFile(shot, colorPNG(40, 20), 0o600)
	out, _, err := runEvidence(t, "", "put", "--title", "Preview", "--source", "browser-use", shot, "-m", "a note", "--name", "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Fields(out)[0]

	// Kept: a TTY with images on shows a preview under the image item only.
	fakeTTY(t, true)
	imageEnv(t, "halfblock")
	out, _, err = runEvidence(t, "", "show", id)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out, "\n")
	shotAt, firstImg := -1, -1
	for i, l := range lines {
		if strings.Contains(l, "001-shot.png") {
			shotAt = i
		}
		if firstImg < 0 && termimg.IsImageLine(l) {
			firstImg = i
		}
	}
	if shotAt < 0 || firstImg != shotAt+1 {
		t.Fatalf("preview must sit under the image item:\n%s", out)
	}
	if !strings.Contains(out, "002-note.txt") {
		t.Fatal("text items still listed")
	}
	imageEnv(t, "kitty")
	out, _, _ = runEvidence(t, "", "show", id)
	if !strings.Contains(out, "\x1b_Ga=T") || !strings.ContainsRune(out, termimg.Placeholder) {
		t.Fatal("kitty preview on a kitty terminal")
	}

	// Refused: --json, --no-images, protocol off and piped stdout carry no escapes.
	cases := map[string]struct {
		tty   bool
		proto string
		args  []string
	}{
		"json":      {true, "kitty", []string{"show", id, "--json"}},
		"no-images": {true, "halfblock", []string{"show", id, "--no-images"}},
		"off":       {true, "off", []string{"show", id}},
		"non-tty":   {false, "kitty", []string{"show", id}},
	}
	for name, c := range cases {
		fakeTTY(t, c.tty)
		imageEnv(t, c.proto)
		out, _, err := runEvidence(t, "", c.args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(out, "\x1b") || strings.ContainsRune(out, termimg.Placeholder) || strings.Contains(out, "▀") {
			t.Fatalf("%s: escapes in output %q", name, out)
		}
		if !strings.Contains(out, "001-shot.png") {
			t.Fatalf("%s: item missing", name)
		}
	}
	// Plain show output is byte-identical with images refused either way.
	fakeTTY(t, false)
	plainOut, _, _ := runEvidence(t, "", "show", id)
	fakeTTY(t, true)
	noImg, _, _ := runEvidence(t, "", "show", id, "--no-images")
	if plainOut != noImg {
		t.Fatal("--no-images output equals piped output")
	}
}
