package main

import (
	"strings"
	"testing"
)

func TestMissingFFmpegReleasesPreparedPortsAndAllowsPassthrough(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	ports := freePorts(t, 4)
	cfg, _ := managerTestConfig(t, ports[0], ports[1])
	second, _ := managerTestConfig(t, ports[2], ports[3])
	camera := second.Devices[0]
	camera.Name = "remux"
	camera.Repacketize = true
	cfg.Devices = append(cfg.Devices, camera)
	m := newManager("", cfg)

	gen, err := m.prepareGeneration(t.Context(), cfg, "127.0.0.1")
	if err == nil {
		gen.closePrepared()
		t.Fatal("accepted repacketization without ffmpeg")
	}
	if !strings.Contains(err.Error(), "ffmpeg") || !strings.Contains(err.Error(), camera.Name) {
		t.Fatalf("expected missing ffmpeg error identifying the camera, got %v", err)
	}

	// Reusing both listeners of the first camera also checks cleanup on failure.
	camera.Repacketize = false
	gen, err = m.prepareGeneration(t.Context(), cfg, "127.0.0.1")
	if err != nil {
		t.Fatalf("preparing passthrough after failed reload: %v", err)
	}
	gen.closePrepared()
}
