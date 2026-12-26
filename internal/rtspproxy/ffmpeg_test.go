package rtspproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"
)

func startRelay(t *testing.T, stripSEI bool, sources ...string) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ServeFFmpeg(ctx, ln, sources, stripSEI) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != context.Canceled {
				t.Errorf("relay stopped: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("relay failed to shut down")
		}
	})
	return "rtsp://" + ln.Addr().String()
}

func describe(t *testing.T, raw string, want base.StatusCode) (*gortsplib.Client, *description.Session) {
	t.Helper()
	u, err := base.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	client := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: new(gortsplib.ProtocolTCP)}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	desc, res, err := client.Describe(u)
	if res == nil || res.StatusCode != want || (want == base.StatusOK && err != nil) {
		t.Fatalf("DESCRIBE status = %v, err %v, want %d", res, err, want)
	}
	return client, desc
}

func TestFFmpegRejectsUnknownAndUnauthenticatedSources(t *testing.T) {
	addr := startRelay(t, false, "rtsp://user:password@127.0.0.1:1/video?profile=1")
	describe(t, addr+"/video?profile=2", base.StatusNotFound)
	describe(t, addr+"/video?profile=1", base.StatusUnauthorized)
}

type testCamera struct {
	stream *gortsplib.ServerStream
	plays  atomic.Int32
	conns  atomic.Int32
}

func (h *testCamera) OnConnOpen(*gortsplib.ServerHandlerOnConnOpenCtx)   { h.conns.Add(1) }
func (h *testCamera) OnConnClose(*gortsplib.ServerHandlerOnConnCloseCtx) { h.conns.Add(-1) }
func (h *testCamera) OnDescribe(c *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !c.Conn.VerifyCredentials(c.Request, "viewer", "testpass") {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	if (c.Path != "/video" || c.Query != "profile=1") && c.Path != "/chID=12&streamType=main&linkType=tcp" {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, h.stream, nil
}
func (h *testCamera) OnSetup(c *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !c.Conn.VerifyCredentials(c.Request, "viewer", "testpass") {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	return &base.Response{StatusCode: base.StatusOK}, h.stream, nil
}
func (h *testCamera) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	h.plays.Add(1)
	return &base.Response{StatusCode: base.StatusOK}, nil
}

var cameraSEI = []byte{6, 229, 1, 42, 0x80}

func startCamera(t *testing.T, method auth.Method) (*testCamera, string, []byte) {
	t.Helper()
	return startCameraWithMode(t, method, 1)
}

func startCameraWithMode(t *testing.T, method auth.Method, advertisedMode int) (*testCamera, string, []byte) {
	t.Helper()
	raw, err := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10", "-frames:v", "1",
		"-c:v", "libx264", "-threads", "1", "-f", "h264", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	var frame h264.AnnexB
	if err := frame.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	video := &format.H264{PayloadTyp: 96, PacketizationMode: advertisedMode}
	var idr []byte
	for _, nalu := range frame {
		switch nalu[0] & 31 {
		case 7:
			video.SPS = nalu
		case 8:
			video.PPS = nalu
		case 5:
			idr = nalu
		}
	}
	if len(idr) < 1500 {
		t.Fatal("expected a large synthetic IDR")
	}
	// Match the camera's SPS, PPS, SEI (payload type 229), IDR sequence.
	frame = h264.AnnexB{video.SPS, video.PPS, cameraSEI, idr}
	media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{video}}
	camera := &testCamera{}
	upstream := &gortsplib.Server{
		Handler: camera, RTSPAddress: "127.0.0.1:0",
		AuthMethods: []auth.Method{method},
	}
	camera.stream = &gortsplib.ServerStream{Server: upstream, Desc: &description.Session{Medias: []*description.Media{media}}}
	if err := upstream.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(upstream.Close)
	if err := camera.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(camera.stream.Close)
	// Some cameras fragment large frames even when their SDP omits the mode.
	enc, err := (&format.H264{PayloadTyp: video.PayloadTyp, PacketizationMode: 1}).CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		var ts uint32
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				packets, err := enc.Encode(frame)
				if err != nil {
					t.Error(err)
					return
				}
				for _, p := range packets {
					p.Timestamp = ts
					if err := camera.stream.WritePacketRTP(media, p); err != nil {
						t.Error(err)
						return
					}
				}
				ts += 9000
			}
		}
	}()
	return camera, "rtsp://" + upstream.NetListener().Addr().String(), idr
}

func TestFFmpegStreamCopy(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	camera, upstream, idr := startCamera(t, auth.MethodDigestMD5)
	const path = "/video?profile=1"
	addr := startRelay(t, false, viewerURL(upstream+path))
	client, desc := describe(t, viewerURL(addr+path), base.StatusOK)
	other, _ := describe(t, viewerURL(addr+path), base.StatusOK)
	if camera.plays.Load() != 1 {
		t.Fatal("two readers did not share a single FFmpeg process")
	}
	other.Close()
	checkStreamCopy(t, camera, client, desc, idr)
}

func TestStripSEIWithConfiguredLogin(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	camera, upstream, idr := startCamera(t, auth.MethodDigestMD5)
	const path = "/video?profile=1"
	addr := startRelay(t, true, viewerURL(upstream+path))
	client, desc := describe(t, viewerURL(addr+path), base.StatusOK)
	checkPlayback(t, camera, client, desc, idr, true, true)
}

func checkStreamCopy(t *testing.T, camera *testCamera, client *gortsplib.Client, desc *description.Session, idr []byte) {
	t.Helper()
	checkPlayback(t, camera, client, desc, idr, true, false)
}

func checkPlayback(t *testing.T, camera *testCamera, client *gortsplib.Client, desc *description.Session, idr []byte, remux, stripSEI bool) {
	t.Helper()
	if err := client.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		t.Fatal(err)
	}
	decoder, err := desc.Medias[0].Formats[0].(*format.H264).CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var oversized atomic.Bool
	got := make(chan struct{}, 1)
	client.OnPacketRTPAny(func(_ *description.Media, _ format.Format, p *rtp.Packet) {
		if p.MarshalSize() > 1200 {
			oversized.Store(true)
		}
		if remux && p.MarshalSize() > 1200 {
			t.Errorf("FFmpeg sent %d-byte RTP packet", p.MarshalSize())
		}
		nalus, _ := decoder.Decode(p)
		var sps, pps, sei bool
		for _, nalu := range nalus {
			switch nalu[0] & 31 {
			case 7:
				sps = true
			case 8:
				pps = true
			case 6:
				if stripSEI {
					t.Error("SEI survived filtering")
				}
				sei = bytes.Equal(nalu, cameraSEI)
			}
			if bytes.Equal(nalu, idr) && sps && pps && sei != stripSEI {
				select {
				case got <- struct{}{}:
				default:
				}
			}
		}
	})
	if _, err := client.Play(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
		if !remux && !oversized.Load() {
			t.Fatal("passthrough changed the camera packet sizes")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missing SPS, PPS, expected SEI state or original IDR")
	}
	client.Close()
	deadline := time.Now().Add(3 * time.Second)
	for camera.conns.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("FFmpeg still connected after last reader left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRemuxDiagnostics(t *testing.T) {
	for _, tc := range []struct{ stderr, want string }{
		{"rtsp://user:secret@host/path?token=secret: method DESCRIBE failed: 401 Unauthorized", "RTSP DESCRIBE returned 401: "},
		{"rtsp://user:secret@host: Server returned 401 Unauthorized", "401 Unauthorized: "},
		{"method ANNOUNCE failed: 403 secret", "RTSP ANNOUNCE returned 403: "},
		{"rtsp://user:secret@host: Connection refused", "Connection refused: "},
		{"unknown error including secret", ""},
	} {
		err := &exec.ExitError{Stderr: []byte(tc.stderr)}
		got := remuxError(err)
		if got.Error() != tc.want+err.Error() || len(err.Stderr) > 0 {
			t.Errorf("unexpected diagnostic: %v", got)
		}
	}
}

type rejectCamera struct{ status base.StatusCode }

func (h rejectCamera) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: h.status}, nil, nil
}

func TestFFmpegUpstreamFailure(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	for _, status := range []base.StatusCode{base.StatusUnauthorized, base.StatusNotFound} {
		upstream := &gortsplib.Server{Handler: rejectCamera{status}, RTSPAddress: "127.0.0.1:0"}
		if err := upstream.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(upstream.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		job := remux{token: "/private"}
		err := job.run(ctx, "rtsp://"+upstream.NetListener().Addr().String()+"/chID=12&streamType=main&linkType=tcp", false)
		cancel()
		var exit *exec.ExitError
		// Some FFmpeg builds report only the server status at loglevel error.
		if !errors.As(err, &exit) {
			t.Fatalf("expected FFmpeg failure, got %v", err)
		}
		reason := strings.TrimPrefix(err.Error(), "RTSP DESCRIBE returned ")
		if !strings.HasPrefix(reason, fmt.Sprint(int(status))) {
			t.Fatalf("status %d: %v", status, err)
		}
		t.Log(err)
	}
}

func TestStripSEIWithMissingPacketizationMode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	camera, upstream, idr := startCameraWithMode(t, auth.MethodBasic, 0)
	const path = "/chID=12&streamType=main&linkType=tcp"
	addr := startProxyBinary(t, upstream+path)
	client, desc := describe(t, viewerURL(addr+path), base.StatusOK)
	if desc.Medias[0].Formats[0].(*format.H264).PacketizationMode != 1 {
		t.Error("reader SDP does not allow fragmented FFmpeg output")
	}
	checkPlayback(t, camera, client, desc, idr, true, true)
}

// Exercise YAML loading and listener selection with the same binary we ship.
func startProxyBinary(t *testing.T, source string) string {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "onvif-proxy")
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/onvif-proxy").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, output)
	}
	var ports [2]int
	var listeners [2]net.Listener
	for i := range listeners {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		listeners[i] = ln
		ports[i] = ln.Addr().(*net.TCPAddr).Port
	}
	cfg := filepath.Join(dir, "config.yaml")
	data := fmt.Sprintf(`server: {discovery: false, advertise_ip: "127.0.0.1"}
web: {enabled: false}
devices:
  - name: test
    strip_sei: true
    repacketize: true
    ports: {soap: %d, rtsp: %d}
    streams:
      - {name: main, rtsp: "%s", codec: h264, width: 320, height: 240, framerate: 10, bitrate: 1024}
`, ports[0], ports[1], source)
	if err := os.WriteFile(cfg, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	addr := listeners[1].Addr().String()
	for _, ln := range listeners {
		ln.Close()
	}
	cmd := exec.Command(binary, "-config", cfg)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		c, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
			return "rtsp://" + addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("proxy did not start")
	return ""
}
