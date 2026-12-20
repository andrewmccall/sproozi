package localsetup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/pki"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session/home"
)

// Check is one diagnostic result. Component separates Docker, image,
// network, TLS, provider, service and state failures.
type Check struct {
	Component string `json:"component"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail"`
	Next      string `json:"next,omitempty"`
}

// Report is the doctor's complete result.
type Report struct {
	Root   string  `json:"root"`
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

func (r *Report) add(component string, err error, detail string) {
	c := Check{Component: component, OK: err == nil, Detail: detail}
	if err != nil {
		c.Detail = err.Error()
		if f, ok := errors.AsType[*Failure](err); ok {
			c.Detail, c.Next = f.Err.Error(), f.Next
		}
	}
	r.Checks = append(r.Checks, c)
}

// checkCredentials adds a credential check, and with checkProvider a
// provider check, for each harness the installation journal names.
func checkCredentials(ctx context.Context, r *Report, l Layout, inst Installation, checkProvider bool) {
	for _, h := range inst.Harnesses {
		if err := h.Harness.Validate(); err != nil {
			// A journal a later release wrote can name a harness this
			// release does not know; nothing here can repair that entry.
			r.add("credential", fail("credential", fmt.Errorf("installation journal %s names harness %q, which this "+
				"release of sproozi does not know", l.Installation(), h.Harness),
				"use the sproozi release that added it, or move "+l.Installation()+
					" aside and run sproozi init to start over"), "")
			continue
		}
		provider, err := ProviderFor(h.Harness, h.Mechanism())
		if err != nil {
			r.add("credential", fail("credential", err, "use the sproozi release that added "+string(h.Harness)), "")
			continue
		}
		if h.Credential == "" {
			r.add("credential", nil, fmt.Sprintf("%s signs in to %s itself; run /login in its session", h.Harness, provider.Name))
			continue
		}
		key, err := privatefs.ReadFile(h.Credential, 16<<10)
		if err != nil {
			err = fail("credential", err, "sproozi credentials set "+string(h.Harness))
		}
		r.add("credential", err, fmt.Sprintf("%s credential for %s is stored privately", provider.Name, h.Harness))
		if err == nil && checkProvider && h.Kind == "" {
			r.add("provider", CheckCredential(ctx, h.Harness, h.ProviderURL, h.ProviderCAFile, string(key),
				fmt.Sprintf("replace it with \"sproozi credentials set %s\"", h.Harness)), provider.Name+" accepted the credential")
		}
	}
}

// tokenFix says how to supply the key for a token file that holds a
// placeholder or nothing. "credentials set" writes the file setup records for
// the harness, so it is the advice only for that file; a hand-edited path is
// written directly.
func tokenFix(inst Installation, t home.TokenProblem) string {
	for _, h := range inst.Harnesses {
		if h.Harness == t.Harness && h.Credential == t.Path {
			return "run sproozi credentials set " + string(h.Harness)
		}
	}
	return "write the provider API key to " + t.Path
}

// Doctor checks the installation without changing installation-owned state.
// The restricted-path probe starts and removes temporary probe containers.
// Provider validation lists models only and is opt-in.
func Doctor(ctx context.Context, l Layout, checkProvider bool) (r Report) {
	r = Report{Root: l.Root}
	defer func() {
		r.OK = true
		for _, c := range r.Checks {
			r.OK = r.OK && c.OK
		}
	}()
	for _, dir := range []string{l.Root, l.Credentials(), l.PKI(), l.State(), l.DockerCLI(), l.Logs(), l.Profile()} {
		if err := privatefs.Check(dir, true); err != nil {
			r.add("permissions", fail("permissions", err, "restore owner-only mode 0700 on "+dir), "")
			return r
		}
	}
	r.add("permissions", nil, "private directories are owner-only")
	inst, err := LoadInstallation(l)
	if err != nil || inst.Image == nil || inst.Network == nil || inst.Endpoint == nil || len(inst.Harnesses) == 0 {
		r.add("installation", fail("installation", fmt.Errorf("incomplete installation journal: %v", err), "run sproozi init"), "")
		return r
	}
	config, err := home.ReadConfig(l.Config())
	if err == nil {
		// The service refuses to start on any of these, so each is a failure.
		problems, tokens := config.ServeProblems(), config.ProviderTokenFindings()
		for _, problem := range problems {
			r.add("config", fail("config", errors.New(problem), "edit "+l.Config()+" to correct it"), "")
		}
		for _, token := range tokens {
			// The configuration is fine; the key file is what to fix.
			r.add("credential", fail("credential", errors.New(token.Message), tokenFix(inst, token)), "")
		}
		if len(problems)+len(tokens) != 0 {
			return r
		}
	}
	r.add("config", err, "configuration "+l.Config()+" is valid")
	if err != nil {
		return r
	}
	checkProfile(&r, config.Local.ProfileDirectory)
	checkConfiguredImage(&r, l, inst, config)
	docker, err := DiscoverDocker(ctx, l.DockerCLI())
	r.add("docker", err, "engine at "+docker.Socket+" runs Linux containers")
	if err != nil {
		return r
	}
	err = VerifyImage(ctx, docker, *inst.Image)
	if err == nil {
		err = verifyContract(ctx, docker, inst.Image)
	}
	detail := fmt.Sprintf("%s provides helper contract %s", inst.Image.ID, helperContract)
	if release := ReleaseImageChange(inst); release != "" {
		detail += fmt.Sprintf("; this release of sproozi has another, %s; %s", release, EarlierImageLoses)
	}
	r.add("image", err, detail)
	network, err := inspectNetwork(ctx, docker, inst.Network.Name, inst.ID)
	r.add("network", err, fmt.Sprintf("%s (%s) is owned by this installation", network.Name, network.Subnet))
	checkCredentials(ctx, &r, l, inst, checkProvider)
	store, err := pki.Open(l.PKI(), pki.DefaultPolicy, nil)
	var trust []byte
	if err == nil {
		var status CertificateStatus
		status, err = Certificates(store)
		if err == nil {
			trust, err = privatefs.ReadFile(store.TrustPath(), 64<<10)
			r.add("tls", err, fmt.Sprintf("leaf expires %s, renews after %s; CA %d expires %s", status.LeafNotAfter.Format(time.RFC3339),
				status.RenewAt.Format(time.RFC3339), status.Serving, status.CANotAfter.Format(time.RFC3339)))
		}
	}
	if err != nil {
		r.add("tls", fail("tls", err, "run sproozi certificates status"), "")
		return r
	}
	service := ServiceState(ctx, l, config)
	checkStorage(&r, service)
	if err = service.notReady(); err != nil {
		r.add("service", err, "")
		return r
	}
	if !service.Running {
		r.add("service", fail("service", errors.New("the service is not running, so the path check cannot run"),
			"sproozi service start, then sproozi doctor"), "")
		return r
	}
	if service.RestartPending != "" {
		// The running service still serves the earlier settings, so a probe
		// of the new ones would fail for a reason doctor already knows.
		r.add("service", fail("service", errors.New("restart pending: "+service.RestartPending), ""), "")
		return r
	}
	r.add("service", nil, fmt.Sprintf("running with %d active session(s); log %s", len(service.Active), service.Log))
	r.add("proxy", nil, proxyDetail(service.Proxy))
	if ip := net.ParseIP(inst.Endpoint.ListenHost); ip != nil && ip.IsUnspecified() {
		r.add("network", nil, fmt.Sprintf("warning: the gateway listens on every interface because no narrower address "+
			"reached workers; allow its ports only from the Docker network in the host firewall (ports %v)", ports(inst)))
	}
	for _, h := range inst.Harnesses {
		report, err := ProbePath(ctx, docker, inst.ID, *inst.Image, network, inst.Endpoint.GatewayIPv4, h.Port, trust)
		denied := 0
		for _, d := range report.Denied {
			if !d.Reached {
				denied++
			}
		}
		r.add("path", err, fmt.Sprintf("%s worker verified gateway TLS at %s and %d forbidden paths were denied", h.Harness, report.Gateway, denied))
	}
	return r
}

// checkStorage names each damaged session with the command that gets out of it,
// and otherwise what keeps the service from deleting what no session needs.
func checkStorage(r *Report, service ServiceStatus) {
	damaged := false
	for _, s := range service.sessions {
		if s.Problem == "" {
			continue
		}
		damaged = true
		what, until := "can't be used now", "that is corrected"
		switch s.Phase {
		case string(home.PhaseDamaged):
			what, until = "is damaged", "it is removed"
		case string(home.PhaseNeedsUpdate):
			what, until = "needs a newer Sproozi", "then"
		}
		r.add("storage", fail("storage", fmt.Errorf("session %s %s, and until %s nothing is cleaned up: %s", s.ID, what,
			until, s.Problem), cmp.Or(s.Next, "correct that, then run sproozi doctor again")), "")
	}
	if !damaged && service.CleanupHeld != "" {
		r.add("storage", fail("storage", errors.New("some files that no session needs are kept: "+service.CleanupHeld),
			"restore the file from a backup, or, if no session needs it, move it out of the folder"), "")
	}
}

// checkConfiguredImage fails when the configuration, which sessions follow,
// names another image than the installation records.
func checkConfiguredImage(r *Report, l Layout, inst Installation, c home.Config) {
	if names(c, inst.Image.ID) {
		return
	}
	r.add("image", fail("image", fmt.Errorf("%s records the agent image %s, but sessions run the one in %s, %s",
		l.Installation(), inst.Image.ID, l.Config(), c.Local.NativeImageID),
		"run sproozi images prepare --image "+inst.Image.ID), "")
}

// CertificateStatus summarises the local CA and serving leaf.
type CertificateStatus struct {
	Serving      int           `json:"servingGeneration"`
	Trusted      []int         `json:"trustedGenerations"`
	Fingerprint  string        `json:"issuerFingerprint"`
	CANotAfter   time.Time     `json:"caNotAfter"`
	RotateAt     time.Time     `json:"rotateAt"`
	LeafNotAfter time.Time     `json:"leafNotAfter"`
	RenewAt      time.Time     `json:"renewAt"`
	Names        pki.Names     `json:"names"`
	Rotation     *pki.Rotation `json:"rotation,omitempty"`
	Waiting      []string      `json:"waitingFor,omitempty"`
}

// Certificates reports the store's committed state.
func Certificates(store *pki.Store) (CertificateStatus, error) {
	cert, _, st, err := store.Serving()
	if err != nil {
		return CertificateStatus{}, err
	}
	s := CertificateStatus{Serving: st.Serving, Trusted: st.Trusted, LeafNotAfter: cert.Leaf.NotAfter,
		RenewAt: store.Policy().RenewAt(cert.Leaf), Names: st.Names, Rotation: st.Rotation}
	for _, g := range st.Generations {
		if g.ID == st.Serving {
			s.Fingerprint, s.CANotAfter, s.RotateAt = g.Fingerprint, g.NotAfter, g.NotAfter.Add(-store.Policy().RotateBefore)
		}
	}
	if st.Rotation != nil {
		lacking, err := store.Lacking(st.Rotation.To)
		if err != nil {
			return s, err
		}
		for _, c := range lacking {
			s.Waiting = append(s.Waiting, c.ID)
		}
	}
	return s, nil
}

// PKIStore opens the installation's certificate store.
func PKIStore(l Layout) (*pki.Store, error) {
	if _, err := privatefs.ReadFile(filepath.Join(l.PKI(), "state.json"), 64<<10); err != nil {
		return nil, fmt.Errorf("no local certificate authority in %s: %w", l.PKI(), err)
	}
	return pki.Open(l.PKI(), pki.DefaultPolicy, nil)
}

func ports(inst Installation) []uint16 {
	out := make([]uint16, 0, len(inst.Harnesses))
	for _, h := range inst.Harnesses {
		out = append(out, h.Port)
	}
	return out
}

// checkProfile reports the profile every launch sends. Each launch archives
// it, so it warns before the archive outgrows its limit.
func checkProfile(r *Report, folder string) {
	profile, err := agentprofile.LoadDirectory(folder)
	if err != nil {
		r.add("profile", fail("profile", err, "fix "+folder+"; see the profile reference"), "")
		return
	}
	archive, _, err := profile.Archive()
	if err != nil {
		r.add("profile", fail("profile", fmt.Errorf("profile %s cannot be sent to a session: %w", folder, err),
			"remove skill files from "+folder), "")
		return
	}
	names := make([]string, 0, len(profile.Skills))
	for _, s := range profile.Skills {
		names = append(names, s.Name)
	}
	detail := fmt.Sprintf("%s: %d skills [%s], archive %d of %d bytes", folder, len(names), strings.Join(names, ", "),
		len(archive), agentprofile.MaxArchiveBytes)
	if len(archive) > agentprofile.MaxArchiveBytes*3/4 {
		detail = "warning: " + detail + "; near the profile size limit"
	}
	r.add("profile", nil, detail)
	if ignored, err := agentprofile.Ignored(folder); err == nil && len(ignored) > 0 {
		r.add("profile", nil, "ignored because no harness reads them: "+strings.Join(ignored, ", "))
	}
}

// proxyDetail says which outgoing proxy the running service's gateway uses.
// The service keeps the environment of the command that started it, so it
// also says when this command's environment would give a service started
// from it another proxy, or would stop it starting.
func proxyDetail(service string) string {
	detail := "the gateway's outgoing proxy: " + service
	if service == "" {
		detail = "the running service does not report its outgoing proxy; restart it to see it"
	}
	own, err := upstream.Check()
	switch {
	case err != nil:
		detail += "; a service started from this environment would not start: " + err.Error()
	case service != "" && own != service:
		detail += "; a service started from this environment would use " + own
	}
	return detail
}
