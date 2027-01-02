package magpie

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

const (
	modeDisabled = "disabled"
	modeStrict   = "strict"
	modeManaged  = "managed"
	communityID  = "magpie-community"
)

var (
	errDeployment = errors.New("invalid_deployment")
	errBunMissing = errors.New("bun_not_found")
	errBunVersion = errors.New("bun_incompatible")
)

// Capture operator input before the CLI imports .env. The handler and the host
// share this snapshot; only the contents of the deployment file may change.
type deployment struct {
	mode, policyFile string
	managed          *managedRuntime
}

type managedRuntime struct {
	root, executable string
	profiles         []managedProfile
	mu               sync.Mutex
	checked          os.FileInfo
}

func captureDeployment() deployment {
	if !RuntimeSupported {
		return deployment{mode: modeDisabled}
	}
	d := deployment{mode: strings.TrimSpace(os.Getenv("CLIPROXY_MAGPIE_MODE")), policyFile: os.Getenv(policyEnv)}
	switch d.mode {
	case "":
		d.mode = modeStrict
		if d.policyFile == "" {
			d.mode = modeDisabled
		}
	case modeStrict:
	case modeDisabled:
		d.policyFile = ""
	case modeManaged:
		m := &managedRuntime{root: os.Getenv("CLIPROXY_MAGPIE_ROOT"), executable: os.Getenv("CLIPROXY_MAGPIE_BUN"), profiles: builtInProfiles()}
		if m.root == "" {
			if home, err := os.UserHomeDir(); err == nil {
				m.root = filepath.Join(home, ".cliproxyapi", "magpie-store")
			}
		}
		if m.executable == "" && d.policyFile == "" {
			if path, err := exec.LookPath("bun"); err == nil {
				m.executable = path
			}
		}
		d.managed = m
	default:
		return deployment{mode: modeDisabled}
	}
	return d
}

// NewHost constructs a host with exactly the deployment authority of this store.
func (s *PluginStore) NewHost() *pluginhost.Host { return newHost(s.deployment) }

func (d deployment) load() (*policy, error) {
	if d.mode == modeDisabled || !RuntimeSupported {
		return nil, errStoreUnavailable
	}
	var p *policy
	if d.policyFile != "" {
		var err error
		p, err = loadPolicy(d.policyFile)
		if err != nil {
			return nil, errDeployment
		}
	} else if d.managed == nil {
		return nil, errDeployment
	} else {
		path := d.managed.executable
		if path == "" {
			return nil, errBunMissing
		}
		if !cleanAbsolute(path) {
			return nil, errDeployment
		}
		exe, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, errBunMissing
		}
		p = &policy{Executable: exe, requestedExecutable: path}
	}
	if d.managed == nil {
		return p, nil
	}
	if err := d.managed.probe(p.Executable); err != nil {
		return nil, err
	}
	if p.Store == nil {
		root := d.managed.root
		if !cleanAbsolute(root) || root == filepath.Dir(root) || root == p.PackageRoot {
			return nil, errDeployment
		}
		if err := os.MkdirAll(root, 0700); err != nil {
			return nil, errStoreUnavailable
		}
		p.Store = &storePolicy{Root: root, Sources: []store.Source{{ID: communityID, Type: "community"}}}
	}
	if err := p.Store.init(); err != nil {
		return nil, err
	}
	p.Store.attachProfiles(p.Instances, d.managed.profiles)
	return p, nil
}

// Never execute a command supplied by a package, request or editable config.
// A probe has no plugin inputs. Worker launch independently checks the handshake.
func (m *managedRuntime) probe(executable string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, err := os.Lstat(executable)
	if err != nil || !info.Mode().IsRegular() {
		return errBunMissing
	}
	if m.checked != nil && sameSource(info, m.checked) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), startupLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "--version")
	cmd.Dir = filepath.Dir(executable)
	cmd.Env = []string{"DO_NOT_TRACK=1", "BUN_INSTALL_AUTO=disable"}
	version, err := cmd.Output()
	if err != nil || !compatibleBun(strings.TrimSpace(string(version))) || !unchanged(executable, info) {
		return errBunVersion
	}
	m.checked = info
	return nil
}
