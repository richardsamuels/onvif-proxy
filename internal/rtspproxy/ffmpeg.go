package rtspproxy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/rtp"
	"golang.org/x/net/netutil"
	"golang.org/x/time/rate"
)

type route struct{ path, query string }

func streamRoute(path, query string) route {
	return route{strings.TrimSuffix(path, "/"), query}
}

// ServeFFmpeg accepts readers only. FFmpeg publishes to a separate loopback
// listener for each active source. The client cannot select an upstream URL.
func ServeFFmpeg(ctx context.Context, ln net.Listener, sources []string, stripSEI bool) error {
	defer ln.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h := &readerServer{
		stripSEI: stripSEI,
		// Allow main and sub to reconnect together. Pace rapid retries on
		// this camera without delaying other cameras during a restart.
		starts:  rate.NewLimiter(rate.Every(500*time.Millisecond), 4),
		ctx:     ctx,
		sources: make(map[route]*url.URL),
		active:  make(map[*url.URL]*remux),
	}
	var target string
	var configured bool
	for _, raw := range sources {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "rtsp" || u.Hostname() == "" {
			return errors.New("invalid RTSP source")
		}
		port := u.Port()
		if port == "" {
			port = "554"
		}
		addr := net.JoinHostPort(u.Hostname(), port)
		if target != "" && (addr != target || configured != (u.User != nil)) {
			return errors.New("RTSP listener requires one camera and a consistent authentication mode")
		}
		target, configured = addr, u.User != nil
		key := streamRoute(u.Path, u.RawQuery)
		if other := h.sources[key]; other != nil && other.String() != u.String() {
			return errors.New("ambiguous RTSP source path and query")
		}
		h.sources[key] = u
	}
	// With no stored login, the camera must challenge the reader directly.
	if target != "" && !configured {
		h.buffers = newBufferPool(len(h.sources))
		return serve(ctx, ln, target, h)
	}
	h.server = &gortsplib.Server{
		RTSPAddress: ln.Addr().String(),
		Listen: func(string, string) (net.Listener, error) {
			return netutil.LimitListener(ln, maxConnections), nil
		},
		IdleTimeout: idleTimeout,
		Handler:     h,
	}
	if err := h.server.Start(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, h.server.Close)
	err := h.server.Wait()
	stop()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	cancel()
	h.workers.Wait()
	return err
}

type readerServer struct {
	stripSEI bool
	starts   *rate.Limiter
	buffers  bufferPool
	ctx      context.Context
	server   *gortsplib.Server
	sources  map[route]*url.URL
	mu       sync.Mutex
	active   map[*url.URL]*remux
	workers  sync.WaitGroup
}

func (h *readerServer) OnDescribe(c *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return h.read(c.Conn, c.Request, c.Path, c.Query)
}

func (h *readerServer) OnSetup(c *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return h.read(c.Conn, c.Request, c.Path, c.Query)
}

func (h *readerServer) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (h *readerServer) read(conn *gortsplib.ServerConn, req *base.Request, path, query string) (*base.Response, *gortsplib.ServerStream, error) {
	source := h.sources[streamRoute(path, query)]
	if source == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	if user := source.User; user != nil {
		pass, _ := user.Password()
		if !conn.VerifyCredentials(req, user.Username(), pass) {
			return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
		}
	}

	job := h.subscribe(source, conn)
	select {
	case <-job.ready:
		return &base.Response{StatusCode: base.StatusOK}, job.stream, nil
	case <-job.done:
		return &base.Response{StatusCode: base.StatusBadGateway}, nil, nil
	case <-h.ctx.Done():
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	case <-time.After(15 * time.Second):
		return &base.Response{StatusCode: base.StatusGatewayTimeout}, nil, nil
	}
}

// DESCRIBE and each track's SETUP share the same connection. Count that
// connection once. Idle clients also leave through OnConnClose.
func (h *readerServer) subscribe(source *url.URL, conn *gortsplib.ServerConn) *remux {
	h.mu.Lock()
	defer h.mu.Unlock()
	if job := h.active[source]; job != nil {
		job.readers[conn] = true
		return job
	}

	ctx, cancel := context.WithCancel(h.ctx)
	job := &remux{
		server:  h.server,
		cancel:  cancel,
		readers: map[*gortsplib.ServerConn]bool{conn: true},
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		token:   "/" + rand.Text(),
	}
	h.active[source] = job
	h.workers.Go(func() {
		defer cancel()
		if err := h.run(ctx, job, source.String()); err != nil && ctx.Err() == nil {
			// Never log source URLs, command arguments or FFmpeg stderr.
			log.Printf("RTSP %s: FFmpeg remux failed: %v", h.server.RTSPAddress, err)
		}
		h.mu.Lock()
		if h.active[source] == job {
			delete(h.active, source)
		}
		close(job.done)
		h.mu.Unlock()
	})
	return job
}

func (h *readerServer) OnConnClose(c *gortsplib.ServerHandlerOnConnCloseCtx) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for source, job := range h.active {
		delete(job.readers, c.Conn)
		if len(job.readers) == 0 {
			delete(h.active, source)
			job.cancel()
		}
	}
}

// Bound active remux processes across listeners, including extra viewers.
var remuxSlots = make(chan struct{}, maxConnections)

func (h *readerServer) run(ctx context.Context, job *remux, source string) error {
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := h.starts.Wait(wait); err != nil {
		return err
	}
	select {
	case remuxSlots <- struct{}{}:
		defer func() { <-remuxSlots }()
	case <-wait.Done():
		return wait.Err()
	}
	cancel()
	return job.run(ctx, source, h.stripSEI)
}

// Each remux owns one FFmpeg process and accepts one publisher.
type remux struct {
	forward     func(*rtp.Packet)
	server      *gortsplib.Server
	cancel      context.CancelFunc
	readers     map[*gortsplib.ServerConn]bool
	ready, done chan struct{}
	token       string
	mu          sync.Mutex
	publisher   *gortsplib.ServerSession
	recording   bool
	stream      *gortsplib.ServerStream
}

func (m *remux) run(ctx context.Context, source string, stripSEI bool) error {
	in := &gortsplib.Server{Handler: m, RTSPAddress: "127.0.0.1:0"}
	if err := in.Start(); err != nil {
		return err
	}
	dst := "rtsp://" + in.NetListener().Addr().String() + m.token
	args := []string{
		"-nostdin", "-loglevel", "error",
		"-rtsp_transport", "tcp", "-timeout", "10000000",
		"-analyzeduration", "1000000", "-i", source,
		"-map", "0:v:0", "-map", "0:a?", "-c", "copy",
	}
	if stripSEI {
		args = append(args, "-bsf:v", "filter_units=remove_types=6")
	}
	args = append(args, "-f", "rtsp", "-rtsp_transport", "tcp", "-pkt_size", "1200", dst)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	// Output retains a bounded excerpt of stderr on failure. FFmpeg sends
	// media to the loopback publisher and writes nothing to stdout.
	_, err := cmd.Output()
	in.Close()
	if m.stream != nil {
		m.stream.Close()
	}
	return remuxError(err)
}

// FFmpeg diagnostics may contain camera credentials and the loopback token.
// Emit only known method names, numeric statuses and fixed messages.
var rtspFailure = regexp.MustCompile(`(?i)method (OPTIONS|DESCRIBE|SETUP|PLAY|ANNOUNCE|RECORD|TEARDOWN) failed: ([45][0-9]{2})\b`)

func remuxError(err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	diagnostic := string(exit.Stderr)
	exit.Stderr = nil
	if match := rtspFailure.FindStringSubmatch(diagnostic); match != nil {
		return fmt.Errorf("RTSP %s returned %s: %w", strings.ToUpper(match[1]), match[2], err)
	}
	for _, reason := range []string{
		"401 Unauthorized", "403 Forbidden", "404 Not Found", "461 Unsupported Transport",
		"Connection refused", "Connection timed out", "No route to host",
		"Invalid data found when processing input", "Option not found", "Unrecognized option",
		"matches no streams", "Could not write header", "Broken pipe",
	} {
		if strings.Contains(diagnostic, reason) {
			return fmt.Errorf("%s: %w", reason, err)
		}
	}
	return err
}

func (m *remux) OnAnnounce(c *gortsplib.ServerHandlerOnAnnounceCtx) (*base.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.Path != m.token || m.publisher != nil {
		return &base.Response{StatusCode: base.StatusForbidden}, nil
	}
	if m.forward != nil {
		m.publisher = c.Session
		return &base.Response{StatusCode: base.StatusOK}, nil
	}
	stream := &gortsplib.ServerStream{Server: m.server, Desc: c.Description}
	if err := stream.Initialize(); err != nil {
		return &base.Response{StatusCode: base.StatusInternalServerError}, err
	}
	m.stream = stream
	m.publisher = c.Session
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (m *remux) OnSetup(c *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if c.Session.State() != gortsplib.ServerSessionStatePreRecord {
		return &base.Response{StatusCode: base.StatusForbidden}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, nil, nil
}

func (m *remux) OnRecord(c *gortsplib.ServerHandlerOnRecordCtx) (*base.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.Session != m.publisher || m.recording {
		return &base.Response{StatusCode: base.StatusForbidden}, nil
	}
	m.recording = true
	c.Session.OnPacketRTPAny(func(media *description.Media, _ format.Format, packet *rtp.Packet) {
		if m.forward != nil {
			m.forward(packet)
		} else {
			_ = m.stream.WritePacketRTP(media, packet)
		}
	})
	close(m.ready)
	return &base.Response{StatusCode: base.StatusOK}, nil
}
