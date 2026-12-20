package generatedingress

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"strings"

	runtimeprocess "github.com/hostd/hostd/internal/runtime/process"
)

// Stage, active, autosave, reconcile and active.next, plus tar framing.
const gatewayWithdrawalArchiveLimit = 5*gatewayV2MaxConfigBytes + 16<<10

func (m *Manager) withdrawalFilesMatch(ctx context.Context, target gatewayCurrentPhysicalTarget,
	active, proposed []byte, candidate, next bool,
) bool {
	result, err := m.runner.Run(ctx, runtimeprocess.CommandRequest{
		Executable: m.options.DockerExecutable,
		Args:       []string{"container", "cp", target.Resources.FinalContainer.ID + ":/config/.", "-"},
		Directory:  m.options.WorkingDirectory, Env: append([]string(nil), m.dockerEnv...),
		Timeout: m.options.CommandTimeout, OutputLimit: gatewayWithdrawalArchiveLimit,
	})
	defer clearResult(&result)
	return err == nil && ctx.Err() == nil && !result.StdoutTruncated && !result.StderrTruncated && len(result.Stderr) == 0 &&
		gatewayWithdrawalFilesMatch(result.Stdout, active, proposed, candidate, next)
}

// Check both destinations before any copy. A link, directory, duplicate,
// unexpected owner or unrecognized entry must never become a write target.
// An interrupted staging file may be overwritten, but cannot be used until
// the directory readback proves its exact proposed bytes.
func gatewayWithdrawalFilesMatch(archive, active, proposed []byte, candidate, next bool) bool {
	const block = 512
	if len(archive) > gatewayWithdrawalArchiveLimit || len(archive)%block != 0 ||
		len(active) == 0 || len(proposed) == 0 || (next && !candidate) {
		return false
	}
	source := bytes.NewReader(archive)
	reader := tar.NewReader(source)
	root, err := reader.Next()
	if err != nil || len(archive)-source.Len() != block || (root.Name != "." && root.Name != "./") ||
		root.Typeflag != tar.TypeDir || root.Size != 0 || root.Linkname != "" || root.Uid != 0 || root.Gid != 0 || root.Mode&0o022 != 0 {
		return false
	}
	seen := make(map[string]bool)
	offset := block
	for {
		h, err := reader.Next()
		if err == io.EOF {
			return len(archive) >= offset+2*block && allGatewayRebindTarZero(archive[offset:]) &&
				seen[gatewayV2ActiveConfigFile] && (!candidate || seen[gatewayCurrentPhysicalConfigFilename]) &&
				(!next || seen["active.next.json"]) && (!seen["caddy/autosave.json"] || seen["caddy/"])
		}
		if err != nil || len(archive)-source.Len() != offset+block {
			return false
		}
		offset += block
		name := strings.TrimPrefix(h.Name, "./")
		if seen[name] {
			return false
		}
		seen[name] = true
		if validGatewayRebindPinnedImageConfigDirectory(h) {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Linkname != "" || h.Size < 0 || h.Size > gatewayV2MaxConfigBytes ||
			offset+int(h.Size) > len(archive) {
			return false
		}
		body := archive[offset : offset+int(h.Size)]
		if name == "caddy/autosave.json" {
			if !validGatewayRebindConfigAutosaveHeader(h, body) {
				return false
			}
		} else {
			if h.Uid != 0 || h.Gid != 0 || h.Mode != 0o644 {
				return false
			}
			switch name {
			case gatewayV2StageConfigFilename:
			case gatewayV2ActiveConfigFile:
				if !bytes.Equal(body, active) {
					return false
				}
			case gatewayCurrentPhysicalConfigFilename:
				if candidate && !bytes.Equal(body, proposed) {
					return false
				}
			case "active.next.json":
				if next && !bytes.Equal(body, proposed) {
					return false
				}
			default:
				return false
			}
		}
		end := offset + len(body)
		offset += (len(body) + block - 1) / block * block
		if !allGatewayRebindTarZero(archive[end:offset]) {
			return false
		}
	}
}
