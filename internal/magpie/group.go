package magpie

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// A group is one immutable execution plan. Only the supervisor replaces its
// child; it never replays a call across a process boundary.
type group struct {
	bridge       *bridge
	plan         groupPlan
	work         string
	drainDigest  string // previously authorized selection during a live store swap
	specs        []packageSpec
	metadata     []packageMetadata
	capabilities map[string]map[string]accountCapabilities
	ctx          context.Context
	cancel       context.CancelFunc
	cleaned      chan struct{}

	// Protected by bridge.mu. References outlive publication during a reload.
	leases   map[string]*lease
	proc     *process
	inflight int
	failed   bool
	changed  chan struct{}
	restarts uint64
}

type packageMetadata struct{ author, repository string }

func readMetadata(dir string) (packageMetadata, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return packageMetadata{}, err
	}
	doc := ojson.NewDoc(raw)
	author := doc.Get("author.name").String()
	if author == "" {
		author = doc.Get("author").String()
	}
	if author == "" {
		author, _, _ = strings.Cut(doc.Get("name").String(), "/")
	}
	if author == "" {
		author = "local"
	}
	repo := doc.Get("repository.url").String()
	if repo == "" {
		repo = doc.Get("repository").String()
	}
	repo = strings.TrimSuffix(strings.TrimPrefix(repo, "git+"), ".git")
	if !strings.HasPrefix(repo, "https://github.com/") {
		repo = "local"
	}
	return packageMetadata{author, repo}, nil
}

func prepareGroup(ctx context.Context, b *bridge, plan groupPlan) (*group, error) {
	work, err := os.MkdirTemp("", "cpa-bun-*")
	if err != nil {
		return nil, err
	}
	g := &group{bridge: b, plan: plan, work: work, leases: make(map[string]*lease), cleaned: make(chan struct{}), changed: make(chan struct{})}
	defer func() {
		if g.proc == nil {
			g.cleanup()
		}
	}()
	for _, m := range plan.members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir, errStage := snapshot(plan.root, work, m.approved)
		if errStage != nil {
			return nil, fmt.Errorf("stage %s: %w", m.id, errStage)
		}
		meta, errMeta := readMetadata(dir)
		if errMeta != nil {
			return nil, errMeta
		}
		g.metadata = append(g.metadata, meta)
		g.specs = append(g.specs, packageSpec{ID: m.id, Dir: dir, Version: m.approved.Version, Providers: m.approved.Providers, Options: m.approved.Options, Locked: m.storePackage != "", Profile: m.approved.profile})
	}
	g.proc, err = g.spawn(ctx)
	if err != nil {
		return nil, err
	}
	// The apply context belongs only to preparation, not to the running child.
	g.ctx, g.cancel = context.WithCancel(context.Background())
	return g, nil
}

func (g *group) spawn(ctx context.Context) (*process, error) {
	p, descriptors, err := launch(ctx, g.plan.executable, g.work, g.specs)
	if err != nil {
		return nil, err
	}
	if err := validateDescriptors(g.specs, descriptors); err != nil {
		p.stop()
		return nil, err
	}
	caps := make(map[string]map[string]accountCapabilities, len(descriptors))
	for _, d := range descriptors {
		caps[d.ID] = d.Capabilities
	}
	if g.capabilities == nil {
		g.capabilities = caps
	} else if !reflect.DeepEqual(g.capabilities, caps) {
		p.stop()
		return nil, errors.New("changed account capabilities after restart")
	}
	return p, nil
}

func validateDescriptors(specs []packageSpec, descriptors []descriptor) error {
	expected := make(map[string]map[string]string, len(specs))
	for _, s := range specs {
		expected[s.ID] = s.Providers
	}
	for _, d := range descriptors {
		providers, ok := expected[d.ID]
		if !ok || len(providers) != len(d.Providers) {
			return errors.New("inconsistent package description")
		}
		for js := range d.Providers {
			if _, ok := providers[js]; !ok {
				return errors.New("unapproved provider")
			}
		}
		delete(expected, d.ID)
	}
	if len(expected) != 0 {
		return errors.New("missing package description")
	}
	return nil
}

func (g *group) cleanup() {
	if err := removeWork(g.work); err != nil {
		log.WithError(err).Warn("magpie: failed to remove runtime directory")
	}
	g.bridge.mu.Lock()
	delete(g.bridge.groups, g)
	close(g.cleaned)
	g.bridge.mu.Unlock()
}

func (g *group) setProcess(p *process, failed bool) {
	g.bridge.mu.Lock()
	g.proc, g.failed = p, failed
	if p != nil {
		g.restarts++
	}
	close(g.changed)
	g.changed = make(chan struct{})
	g.bridge.mu.Unlock()
}

func (g *group) supervise() {
	defer g.cleanup()
	p := g.proc
	delay := 100 * time.Millisecond
	started := time.Now()
	failures := 0
	log.WithField("group", g.plan.name).Info("magpie: group ready")
	for {
		if p != nil {
			select {
			case <-g.ctx.Done():
				p.stop()
				return
			case <-p.done:
			}
			g.setProcess(nil, false)
			g.bridge.mu.Lock()
			retired := len(g.leases) == 0
			g.bridge.mu.Unlock()
			if retired {
				return
			}
			if time.Since(started) >= time.Minute {
				failures = 0
				delay = 100 * time.Millisecond
			}
		}
		if failures >= 3 {
			g.setProcess(nil, true)
			log.WithField("group", g.plan.name).Error("magpie: runtime_unavailable; restart limit reached, reapply configuration to retry")
			return
		}
		failures++
		log.WithField("group", g.plan.name).WithField("attempt", failures).Warn("magpie: runtime_unavailable; restarting")
		select {
		case <-g.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay *= 4
		// Re-read the deployment authority before starting another process.
		policy, err := g.bridge.load()
		if err != nil || !g.plan.stillApproved(policy) {
			g.setProcess(nil, true)
			log.WithField("group", g.plan.name).Warn("magpie: restart authorization revoked")
			return
		}
		// A trusted process can still change permissions on files owned by its
		// own UID. Do not re-import modified snapshot bytes after a crash.
		for _, member := range g.plan.members {
			if errVerify := verifyPackage(g.work, member.approved.SHA256, "", member.approved); errVerify != nil {
				g.setProcess(nil, true)
				log.WithField("group", g.plan.name).Warn("magpie: runtime snapshot changed; restart denied")
				return
			}
		}
		p, err = g.spawn(g.ctx)
		if err != nil {
			continue
		}
		started = time.Now()
		g.setProcess(p, false)
		log.WithField("group", g.plan.name).Info("magpie: group recovered")
	}
}

func (p groupPlan) stillApproved(policy *policy) bool {
	if len(p.members) == 1 && p.members[0].storePackage != "" {
		if policy.Store == nil || policy.Executable != p.executable || policy.Store.artifacts() != p.root {
			return false
		}
		state, err := policy.Store.read()
		if err != nil {
			return false
		}
		id := p.members[0].id
		m, ok := policy.Store.authorize(id, state.Installations[id].Current)
		return ok && reflect.DeepEqual(m.approved, p.members[0].approved) && m.storePackage == p.members[0].storePackage
	}
	current := groupPlan{name: p.name, executable: policy.Executable, root: policy.PackageRoot}
	for _, m := range p.members {
		current.members = append(current.members, instance{id: m.id, approved: policy.Instances[m.id]})
	}
	return current.permits(p)
}

// A replacement with unchanged deployment authority can drain responses
// already in flight. Only the cancellation signal crosses generations; login
// state, new outbound requests and writeback remain bound to the live lease.
// Count published or prepared leases, not calls: rejecting a candidate must
// not accidentally revoke its predecessor or leave an orphaned generation.
type streamAuthority struct {
	ctx     context.Context
	cancel  context.CancelFunc
	holders int // under bridge.mu
}

func (g *group) streamAuthorityLocked(id string) *streamAuthority {
	for previous := range g.bridge.groups {
		if old := previous.leases[id]; old != nil && old.streams != nil && previous != g && (g.plan.permits(previous.plan) || g.drainsStore(previous)) {
			old.streams.holders++
			return old.streams
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &streamAuthority{ctx: ctx, cancel: cancel, holders: 1}
}

// Only a still-authorized predecessor from this same source may drain.
func (g *group) drainsStore(old *group) bool {
	if g.drainDigest == "" || g.plan.name != old.plan.name || g.plan.executable != old.plan.executable || g.plan.root != old.plan.root || len(old.plan.members) != 1 {
		return false
	}
	prior := old.plan.members[0]
	next := g.plan.members[0]
	if prior.storePackage != next.storePackage || prior.approved.SHA256 != g.drainDigest {
		return false
	}
	prior.approved.Package, prior.approved.SHA256, prior.approved.Version = next.approved.Package, next.approved.SHA256, next.approved.Version
	return reflect.DeepEqual(prior.approved, next.approved)
}

func (l *lease) release() {
	g := l.group
	g.bridge.mu.Lock()
	if g.leases[l.id] != l {
		g.bridge.mu.Unlock()
		return
	}
	delete(g.leases, l.id)
	if l.streams != nil {
		l.streams.holders--
		if l.streams.holders == 0 {
			l.streams.cancel()
		}
	}
	g.drainLocked()
	if l.accounts != nil {
		l.accounts.cancel()
	}
}

func (g *group) finishCall() {
	g.bridge.mu.Lock()
	g.inflight--
	g.drainLocked()
}

// No new call can start after its lease is removed. Existing calls keep the
// process alive; the last holder tells the supervisor to reap it.
func (g *group) drainLocked() {
	stop := len(g.leases) == 0 && g.inflight == 0
	g.bridge.mu.Unlock()
	if stop {
		g.cancel()
	}
}
