package rtspproxy

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
)

func viewerURL(raw string) string {
	return strings.Replace(raw, "rtsp://", "rtsp://viewer:testpass@", 1)
}

func TestFFmpegReaderSuppliesDigestCredentials(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	camera, upstream, idr := startCamera(t)
	const path = "/video?profile=1"
	// The configured source has no credentials. The camera challenges the
	// reader and verifies the Digest header on both DESCRIBE and SETUP.
	addr := startRelay(t, upstream+path)
	first, _ := describe(t, addr+path, base.StatusUnauthorized)
	first.Close()
	client, desc := describe(t, viewerURL(addr+path), base.StatusOK)

	// Authenticating one reader must never authorize another connection.
	second, _ := describe(t, addr+path, base.StatusUnauthorized)
	second.Close()
	checkStreamCopy(t, camera, client, desc, idr)
	if n := camera.plays.Load(); n != 1 {
		t.Fatalf("camera received %d PLAY requests, want 1", n)
	}
}
