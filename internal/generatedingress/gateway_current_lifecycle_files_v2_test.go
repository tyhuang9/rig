package generatedingress

import (
	"archive/tar"
	"testing"
)

func TestGatewayCurrentLifecycleWithdrawalStagingFiles(t *testing.T) {
	active, proposed := []byte("{}"), []byte(`{"new":1}`)
	files := []gatewayRebindCompositionArchiveFile{
		{name: gatewayV2StageConfigFilename, body: active, mode: 0o644},
		{name: gatewayV2ActiveConfigFile, body: active, mode: 0o644},
		{name: "caddy/autosave.json", body: active, mode: 0o600, uid: 1000, gid: 1000},
		{name: gatewayCurrentPhysicalConfigFilename, body: proposed, mode: 0o644},
		{name: "active.next.json", body: proposed, mode: 0o644},
	}
	for n := 3; n <= len(files); n++ {
		archive := gatewayRebindCompositionArchive(t, files[:n])
		for step := 0; step <= 2; step++ {
			if gatewayWithdrawalFilesMatch(archive, active, proposed, step >= 1, step == 2) != (n >= 3+step) {
				t.Fatalf("incorrect candidate requirements for file count %d and step %d", n, step)
			}
		}
		if gatewayWithdrawalFilesMatch(archive[:len(archive)-512], active, proposed, false, false) ||
			gatewayWithdrawalFilesMatch(append(archive, make([]byte, 513)...), active, proposed, false, false) {
			t.Fatal("truncated or unaligned directory accepted")
		}
	}
	const next = "active.next.json"
	for _, tc := range []struct {
		name   string
		header tar.Header
	}{
		{"candidate symlink", tar.Header{Name: gatewayCurrentPhysicalConfigFilename, Typeflag: tar.TypeSymlink, Linkname: gatewayV2ActiveConfigFile}},
		{"next hardlink", tar.Header{Name: next, Typeflag: tar.TypeLink, Linkname: gatewayV2ActiveConfigFile}},
		{"candidate directory", tar.Header{Name: gatewayCurrentPhysicalConfigFilename, Typeflag: tar.TypeDir, Mode: 0o755}},
		{"duplicate active", tar.Header{Name: "./" + gatewayV2ActiveConfigFile, Typeflag: tar.TypeReg, Mode: 0o644}},
		{"foreign owner", tar.Header{Name: next, Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000}},
		{"writable candidate", tar.Header{Name: gatewayCurrentPhysicalConfigFilename, Typeflag: tar.TypeReg, Mode: 0o666}},
		{"unknown file", tar.Header{Name: "other", Typeflag: tar.TypeReg, Mode: 0o644}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := gatewayRebindStageConfigCopyHeadersTar(t, []tar.Header{
				{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: gatewayV2ActiveConfigFile, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(active))}, tc.header,
			}, active)
			if gatewayWithdrawalFilesMatch(archive, active, proposed, false, false) {
				t.Fatal("unsafe file accepted for staging")
			}
		})
	}
}
