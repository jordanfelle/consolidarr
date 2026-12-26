package engine

import (
	"bytes"
	"context"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jordanfelle/consolidarr/internal/store"
)

// The real extractor, on a generated clip. Skipped where ffmpeg is not installed.
func TestExtractFrame(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	p := filepath.Join(t.TempDir(), "clip.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=3:size=320x240:rate=10", "-c:v", "mpeg4", p).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	img, err := extractFrame(context.Background(), store.Instance{}, p, 1.5)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(img))
	if err != nil || cfg.Width != 640 || cfg.Height != 360 {
		t.Fatalf("%dx%d %v", cfg.Width, cfg.Height, err)
	}
	if _, err := extractFrame(context.Background(), store.Instance{}, p, 15); err == nil {
		t.Fatal("a frame past the end must be an error")
	}
}
