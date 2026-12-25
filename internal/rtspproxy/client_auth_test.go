package rtspproxy

import (
	"context"
	"fmt"
	"github.com/Aiaid/onvif-proxy/internal/config"
	"github.com/Aiaid/onvif-proxy/internal/onvif"
	"github.com/Aiaid/onvif-proxy/internal/soap"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
)

func viewerURL(raw string) string {
	return strings.Replace(raw, "rtsp://", "rtsp://viewer:testpass@", 1)
}

func TestFFmpegReaderSuppliesBasicCredentials(t *testing.T) {
	checkReaderAuth(t, auth.MethodBasic, "/chID=12&streamType=main&linkType=tcp")
}

func TestFFmpegReaderSuppliesDigestCredentials(t *testing.T) {
	checkReaderAuth(t, auth.MethodDigestMD5, "/video?profile=1")
}

func checkReaderAuth(t *testing.T, method auth.Method, path string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	camera, upstream, idr := startCamera(t, method)
	// The configured source has no credentials. The camera challenges the
	// reader and verifies the Authorization header on both DESCRIBE and SETUP.
	addr := startRelay(t, false, upstream+path)
	unknown, _ := describe(t, addr+"/video?profile=other", base.StatusNotFound)
	unknown.Close()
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

// Ask ONVIF once, then use only the cached address as the listener switches
// from passthrough to FFmpeg and back.
func TestCachedStreamURIWithBasicAuth(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	camera, upstream, idr := startCamera(t, auth.MethodBasic)
	const path = "/chID=12&streamType=main&linkType=tcp"
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
devices:
  - name: Test
    ports: {soap: 8081, rtsp: %d}
    streams:
      - {name: main, rtsp: "%s", width: 320, height: 240, framerate: 10, bitrate: 1024}
`, ln.Addr().(*net.TCPAddr).Port, upstream+path)))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices[0]
	cached := getStreamURI(t, d)
	if cached != "rtsp://"+address+path {
		t.Fatalf("unexpected advertised URI %s", cached)
	}
	for i, mode := range []struct{ repacketize, strip bool }{{false, false}, {true, false}, {false, true}, {true, true}, {false, false}} {
		if i != 0 {
			ln, err = net.Listen("tcp4", address)
			if err != nil {
				t.Fatal(err)
			}
		}
		d.Repacketize, d.StripSEI = mode.repacketize, mode.strip
		enabled := d.UsesFFmpeg()
		if d.StreamURI("127.0.0.1", d.Streams[0]) != cached {
			t.Fatal("stream address changed")
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			if enabled {
				done <- ServeFFmpeg(ctx, ln, []string{d.Streams[0].SourceURL()}, d.StripSEI)
			} else {
				done <- Serve(ctx, ln, d.Streams[0].TargetAddr())
			}
		}()
		client, desc := describe(t, viewerURL(cached), base.StatusOK)
		checkPlayback(t, camera, client, desc, idr, enabled, d.StripSEI)
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatal(err)
		}
	}
}

func getStreamURI(t *testing.T, d *config.Device) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	srv := onvif.NewServer(d, onvif.Options{})
	go func() { defer close(done); _ = srv.Serve(ctx, ln) }()
	defer func() { cancel(); <-done }()
	client := http.Client{Timeout: 3 * time.Second}
	body := `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><GetStreamUri xmlns="http://www.onvif.org/ver10/media/wsdl"><ProfileToken>profile_main</ProfileToken></GetStreamUri></s:Body></s:Envelope>`
	resp, err := client.Post("http://"+ln.Addr().String()+"/onvif/media_service", "application/soap+xml", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	uri, ok := soap.ExtractElement(data, "Uri")
	if !ok {
		t.Fatalf("missing GetStreamUri response: %s", data)
	}
	return uri
}
