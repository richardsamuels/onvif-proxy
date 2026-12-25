package onvif

import (
	"context"
	crand "crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aiaid/onvif-proxy/internal/config"
)

const testYAML = `
server:
  advertise_ip: 192.168.1.50
web:
  enabled: false
devices:
  - name: Front Door
    ports:
      soap: 8081
      rtsp: 8551
    info:
      manufacturer: TestCorp
      model: TC-1000
      firmware: 9.9.9
    auth:
      username: admin
      password: secret
    streams:
      - name: main
        rtsp: rtsp://user:pass@10.0.0.5:554/ch1/main
        width: 1920
        height: 1080
        framerate: 25
        bitrate: 4096
      - name: sub
        rtsp: rtsp://user:pass@10.0.0.5:554/ch1/sub
        width: 640
        height: 480
        framerate: 15
        bitrate: 512
`

func testServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := config.Parse([]byte(testYAML))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	dev := cfg.Devices[0]
	dev.UUID = "12345678-1234-1234-1234-1234567890ab"
	dev.MAC = "02:00:00:aa:bb:cc"
	dev.Serial = "12345678"
	return NewServer(dev, Options{AdvertiseIP: "192.168.1.50", Version: "1.0.0"})
}

func soapEnv(header, body string) string {
	return `<?xml version="1.0"?>` +
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"` +
		` xmlns:tds="http://www.onvif.org/ver10/device/wsdl"` +
		` xmlns:trt="http://www.onvif.org/ver10/media/wsdl"` +
		` xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd">` +
		header + `<s:Body>` + body + `</s:Body></s:Envelope>`
}

func wsseHeader(user, password string) string {
	nonceRaw := []byte("0123456789abcdef")
	if _, err := crand.Read(nonceRaw); err != nil {
		panic(err)
	}
	created := time.Now().UTC().Format(time.RFC3339)
	h := sha1.New()
	h.Write(nonceRaw)
	h.Write([]byte(created))
	h.Write([]byte(password))
	digest := base64.StdEncoding.EncodeToString(h.Sum(nil))
	return `<s:Header><wsse:Security><wsse:UsernameToken>` +
		`<wsse:Username>` + user + `</wsse:Username>` +
		`<wsse:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">` + digest + `</wsse:Password>` +
		`<wsse:Nonce>` + base64.StdEncoding.EncodeToString(nonceRaw) + `</wsse:Nonce>` +
		`<wsse:Created>` + created + `</wsse:Created>` +
		`</wsse:UsernameToken></wsse:Security></s:Header>`
}

// post drives a SOAP request through the router and returns the recorder.
func post(t *testing.T, s *Server, path, env string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(env))
	req.Host = "cam.local:8081"
	req.Header.Set("Content-Type", "application/soap+xml")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

func assertValidXML(t *testing.T, b []byte) {
	t.Helper()
	var v any
	if err := xml.Unmarshal(b, &v); err != nil {
		t.Fatalf("response is not valid XML: %v\n%s", err, b)
	}
}

func TestGetSystemDateAndTimeNoAuth(t *testing.T) {
	s := testServer(t)
	// No WSSE header at all: still allowed because GetSystemDateAndTime is
	// exempt even though the device requires auth.
	rec := post(t, s, "/onvif/device_service", soapEnv("", "<tds:GetSystemDateAndTime/>"))
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "GetSystemDateAndTimeResponse") {
		t.Errorf("missing response element:\n%s", rec.Body)
	}
}

func TestGetCapabilitiesScopesInterfaces(t *testing.T) {
	s := testServer(t)
	cases := map[string]string{
		"GetCapabilities":      "<tds:GetCapabilities/>",
		"GetScopes":            "<tds:GetScopes/>",
		"GetNetworkInterfaces": "<tds:GetNetworkInterfaces/>",
	}
	for name, body := range cases {
		env := soapEnv(wsseHeader("admin", "secret"), body)
		rec := post(t, s, "/onvif/device_service", env)
		if rec.Code != 200 {
			t.Errorf("%s: status = %d, want 200\n%s", name, rec.Code, rec.Body)
			continue
		}
		assertValidXML(t, rec.Body.Bytes())
	}
}

func TestUnknownMethodFault(t *testing.T) {
	s := testServer(t)
	env := soapEnv(wsseHeader("admin", "secret"), "<tds:GetSystemLog/>")
	rec := post(t, s, "/onvif/device_service", env)
	if rec.Code != 500 {
		t.Fatalf("status = %d, want 500\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "ActionNotSupported") {
		t.Errorf("subcode missing ActionNotSupported:\n%s", rec.Body)
	}
}

func TestBadWSSEReturns400(t *testing.T) {
	s := testServer(t)
	env := soapEnv(wsseHeader("admin", "wrongpassword"), "<tds:GetDeviceInformation/>")
	rec := post(t, s, "/onvif/device_service", env)
	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "NotAuthorized") {
		t.Errorf("subcode missing NotAuthorized:\n%s", rec.Body)
	}
}

func TestWSSENonceReplayReturns400(t *testing.T) {
	s := testServer(t)
	env := soapEnv(wsseHeader("admin", "secret"), "<tds:GetDeviceInformation/>")
	if rec := post(t, s, "/onvif/device_service", env); rec.Code != 200 {
		t.Fatalf("first request status = %d, want 200\n%s", rec.Code, rec.Body)
	}
	rec := post(t, s, "/onvif/device_service", env)
	if rec.Code != 400 {
		t.Fatalf("replayed request status = %d, want 400\n%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "NotAuthorized") {
		t.Errorf("replay fault missing NotAuthorized:\n%s", rec.Body)
	}
}

func TestSOAPBodyLimitReturnsFault(t *testing.T) {
	s := testServer(t)
	body := strings.Repeat("x", maxSOAPBodyBytes+1)
	rec := post(t, s, "/onvif/device_service", body)
	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "InvalidArgVal") {
		t.Errorf("oversized request missing InvalidArgVal:\n%s", rec.Body)
	}
}

func TestHTTPServerResourceLimits(t *testing.T) {
	srv := testServer(t).httpServer()
	if srv.ReadHeaderTimeout != readHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %s, want %s", srv.ReadHeaderTimeout, readHeaderTimeout)
	}
	if srv.ReadTimeout != readTimeout {
		t.Errorf("ReadTimeout = %s, want %s", srv.ReadTimeout, readTimeout)
	}
	if srv.IdleTimeout != idleTimeout {
		t.Errorf("IdleTimeout = %s, want %s", srv.IdleTimeout, idleTimeout)
	}
	if srv.MaxHeaderBytes != maxHeaderBytes {
		t.Errorf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, maxHeaderBytes)
	}
}

func TestGetDeviceInformationValidAuth(t *testing.T) {
	s := testServer(t)
	env := soapEnv(wsseHeader("admin", "secret"), "<tds:GetDeviceInformation/>")
	rec := post(t, s, "/onvif/device_service", env)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "TestCorp") {
		t.Errorf("manufacturer missing:\n%s", rec.Body)
	}
}

func TestGetProfilesAndStreamUri(t *testing.T) {
	s := testServer(t)

	rec := post(t, s, "/onvif/media_service", soapEnv(wsseHeader("admin", "secret"), "<trt:GetProfiles/>"))
	if rec.Code != 200 {
		t.Fatalf("GetProfiles status = %d\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if strings.Count(rec.Body.String(), "<trt:Profiles") != 2 {
		t.Errorf("want 2 profiles:\n%s", rec.Body)
	}

	streamReq := "<trt:GetStreamUri><trt:ProfileToken>profile_sub</trt:ProfileToken></trt:GetStreamUri>"
	rec = post(t, s, "/onvif/media_service", soapEnv(wsseHeader("admin", "secret"), streamReq))
	if rec.Code != 200 {
		t.Fatalf("GetStreamUri status = %d\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	// Host comes from the request; port is the proxy port (shared ports.rtsp);
	// credentials must never leak into the advertised URI.
	want := "rtsp://cam.local:8551/ch1/sub"
	if !strings.Contains(rec.Body.String(), want) {
		t.Errorf("stream uri = %s, want %q", rec.Body, want)
	}
	if strings.Contains(rec.Body.String(), "user:pass") {
		t.Errorf("credentials leaked into stream uri:\n%s", rec.Body)
	}
}

func TestGetSnapshotUriAndEndpoint(t *testing.T) {
	s := testServer(t)
	s.opts.SnapshotFunc = func(ctx context.Context, streamName string) ([]byte, string, error) {
		return []byte("JPEGDATA"), "image/jpeg", nil
	}

	req := "<trt:GetSnapshotUri><trt:ProfileToken>profile_main</trt:ProfileToken></trt:GetSnapshotUri>"
	rec := post(t, s, "/onvif/media_service", soapEnv(wsseHeader("admin", "secret"), req))
	if rec.Code != 200 {
		t.Fatalf("GetSnapshotUri status = %d\n%s", rec.Code, rec.Body)
	}
	want := "http://cam.local:8081/onvif/snapshot?token=profile_main"
	if !strings.Contains(rec.Body.String(), want) {
		t.Errorf("snapshot uri missing %q:\n%s", want, rec.Body)
	}

	snap := httptest.NewRequest("GET", "/onvif/snapshot?token=profile_main", nil)
	snapRec := httptest.NewRecorder()
	s.mux.ServeHTTP(snapRec, snap)
	if snapRec.Code != 401 {
		t.Fatalf("unauthenticated snapshot status = %d, want 401", snapRec.Code)
	}
	if got := snapRec.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Basic ") {
		t.Errorf("WWW-Authenticate = %q, want Basic challenge", got)
	}

	snap = httptest.NewRequest("GET", "/onvif/snapshot?token=profile_main", nil)
	snap.SetBasicAuth("admin", "wrong")
	snapRec = httptest.NewRecorder()
	s.mux.ServeHTTP(snapRec, snap)
	if snapRec.Code != 401 {
		t.Fatalf("wrong-password snapshot status = %d, want 401", snapRec.Code)
	}

	snap = httptest.NewRequest("GET", "/onvif/snapshot?token=profile_main", nil)
	snap.SetBasicAuth("admin", "secret")
	snapRec = httptest.NewRecorder()
	s.mux.ServeHTTP(snapRec, snap)
	if snapRec.Code != 200 {
		t.Fatalf("authenticated snapshot endpoint status = %d", snapRec.Code)
	}
	if snapRec.Body.String() != "JPEGDATA" {
		t.Errorf("snapshot body = %q", snapRec.Body.String())
	}
}

func TestSnapshotWithoutDeviceAuthRemainsAccessible(t *testing.T) {
	s := testServer(t)
	s.dev.Auth = nil
	s.opts.SnapshotFunc = func(context.Context, string) ([]byte, string, error) {
		return []byte("JPEGDATA"), "image/jpeg", nil
	}

	req := httptest.NewRequest("GET", "/onvif/snapshot?token=profile_main", nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("snapshot status = %d, want 200", rec.Code)
	}
}

func TestUnknownMediaMethodFault(t *testing.T) {
	s := testServer(t)
	env := soapEnv(wsseHeader("admin", "secret"), "<trt:CreateProfile/>")
	rec := post(t, s, "/onvif/media_service", env)
	if rec.Code != 500 {
		t.Fatalf("status = %d, want 500\n%s", rec.Code, rec.Body)
	}
	assertValidXML(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "ActionNotSupported") {
		t.Errorf("missing ActionNotSupported:\n%s", rec.Body)
	}
}

func TestAdoptionIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                string
		info                config.Info
		manufacturer, model string
	}{
		{"Front Door Camera", config.Info{Firmware: "2.0"}, "Front", "Door Camera"},
		{"Garage", config.Info{}, "", "Garage"},
		{"北门", config.Info{}, "", "北门"},
		{"A&B <Driveway>", config.Info{}, "A&B", "<Driveway>"},
		{"Garden", config.Info{Manufacturer: "Acme", Model: "X1"}, "Acme", "X1"},
		{"Hall", config.Info{Manufacturer: "Acme"}, "Acme", "Virtual-Camera"},
		{"Porch", config.Info{Model: "X2"}, "ONVIF-Proxy", "X2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			s.dev.Name = tc.name
			s.dev.Info = tc.info
			rec := post(t, s, "/onvif/device_service", soapEnv(wsseHeader("admin", "secret"), "<tds:GetDeviceInformation/>"))
			var env struct {
				Identity struct {
					Manufacturer, Model, SerialNumber, HardwareId string
				} `xml:"Body>GetDeviceInformationResponse"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			id := env.Identity
			if id.Manufacturer != tc.manufacturer || id.Model != tc.model || id.SerialNumber != s.dev.Serial || id.HardwareId != s.dev.UUID {
				t.Fatalf("unexpected identity %+v", id)
			}
			if tc.info.Manufacturer == "" && tc.info.Model == "" && strings.TrimSpace(id.Manufacturer+" "+id.Model) != tc.name {
				t.Fatal("adoption name differs from configured name")
			}
		})
	}
}

func TestDefaultHardwareScope(t *testing.T) {
	s := testServer(t)
	s.dev.Info = config.Info{}
	for _, scope := range []string{"name", "hardware"} {
		if !strings.Contains(s.scopes(), "onvif://www.onvif.org/"+scope+"/Front%20Door<") {
			t.Errorf("missing %s scope for full camera name", scope)
		}
	}
}
