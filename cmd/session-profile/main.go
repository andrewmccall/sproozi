// Command session-profile serves one administrator-owned Kubernetes placement.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/project"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/placement"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/session/remote"
	"github.com/andrewmccall/sproozi/internal/work"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

type serverConfig struct {
	Harness            harness.NativeKind           `json:"harness"`
	Listen             string                       `json:"listen"`
	CertificateFile    string                       `json:"certificateFile"`
	KeyFile            string                       `json:"keyFile"`
	Principal          string                       `json:"principal"`
	PlacementName      string                       `json:"placementName"`
	Namespace          string                       `json:"namespace"`
	BudgetNamespace    string                       `json:"budgetNamespace,omitempty"`
	GatewayUser        string                       `json:"gatewayUser,omitempty"`
	TemplateName       string                       `json:"templateName"`
	Directory          string                       `json:"directory"`
	InstructionDigest  string                       `json:"instructionDigest"`
	Allowances         map[string]session.Allowance `json:"allowances"`
	MaxDuration        string                       `json:"maxDuration,omitempty"`
	MaxCheckpointBytes int64                        `json:"maxCheckpointBytes"`
	WorkTokenFile      string                       `json:"workTokenFile,omitempty"`
	// WorkTokenMaxDuration caps work submitted with the work token. It is
	// required with workTokenFile and fits within maxDuration when that is set.
	WorkTokenMaxDuration string `json:"workTokenMaxDuration,omitempty"`
	// RemoteControl lets people switch on remote control for the interactive
	// sessions of a harness that signs in itself: the vendor's phone or web
	// app then follows and prompts the session (ADR 0098). Off by default.
	RemoteControl bool `json:"remoteControl,omitempty"`
	// AccountAccess lets the sessions of a harness that signs in itself use
	// what the person keeps in that account, such as files, as the harness does
	// on their own machine (ADR 0098). Omitted allows it.
	AccountAccess *bool `json:"accountAccess,omitempty"`
	// RetainedBytes bounds what remote work keeps on the executor's volume.
	RetainedBytes int64                             `json:"retainedBytes,omitempty"`
	Repositories  map[string]work.Repository        `json:"repositories,omitempty"`
	Projects      map[project.ID]project.Definition `json:"projects,omitempty"`
}

// Configuration field names, as errors name them.
const (
	fieldListen          = "listen"
	fieldCertificateFile = "certificateFile"
	fieldKeyFile         = "keyFile"
	fieldNamespace       = "namespace"
	fieldBudgetNamespace = "budgetNamespace"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "Session profile failed:", err)
		os.Exit(1)
	}
}
func readConfig(path string) (serverConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return serverConfig{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if err != nil || len(data) > 64<<10 {
		return serverConfig{}, errors.New("configuration exceeds bound")
	}
	var value serverConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&value); err != nil {
		return value, err
	}
	if err = decoder.Decode(new(any)); err != io.EOF {
		return value, errors.New("trailing configuration JSON")
	}
	if err = value.Harness.Validate(); err != nil {
		return value, fmt.Errorf("configuration \"harness\": %w", err)
	}
	for _, field := range []struct{ name, value string }{
		{fieldListen, value.Listen}, {fieldCertificateFile, value.CertificateFile}, {fieldKeyFile, value.KeyFile},
	} {
		if field.value == "" {
			return value, fmt.Errorf("configuration %q is required: the executor serves a fixed TLS listener", field.name)
		}
	}
	return value, nil
}

// validateConfig checks the placement settings one field at a time, so a
// mistake names the field to fix instead of failing as one invalid
// configuration. placement.Open checks the same rules again.
func validateConfig(c serverConfig) error {
	invalid := func(field, rule string) error {
		return fmt.Errorf("configuration %q %s", field, rule)
	}
	if c.Principal == "" {
		return invalid("principal", "is required")
	}
	if c.PlacementName == "" {
		return invalid("placementName", "is required")
	}
	if len(validation.IsDNS1123Label(c.Namespace)) != 0 {
		return invalid(fieldNamespace, "must be a Kubernetes namespace name")
	}
	if c.BudgetNamespace != "" && len(validation.IsDNS1123Label(c.BudgetNamespace)) != 0 {
		return invalid(fieldBudgetNamespace, "must be a Kubernetes namespace name")
	}
	if c.GatewayUser != "" {
		if _, err := gatewayNamespace(c.GatewayUser); err != nil {
			return err
		}
	}
	if len(validation.IsDNS1123Subdomain(c.TemplateName)) != 0 {
		return invalid("templateName", "must be an AgentTemplate name")
	}
	if !filepath.IsAbs(c.Directory) {
		return invalid("directory", "must be an absolute path")
	}
	if digest, err := hex.DecodeString(c.InstructionDigest); err != nil || len(digest) != 32 ||
		hex.EncodeToString(digest) != c.InstructionDigest {
		return invalid("instructionDigest", "must be 64 lowercase hexadecimal characters (a SHA-256 digest)")
	}
	if len(c.Allowances) == 0 || len(c.Allowances) > 32 {
		return invalid("allowances", "must hold between 1 and 32 capabilities")
	}
	// A bound of 0 is an exhausted allowance, never a configured one
	// (ADR 0051): leaving the entry out is what forbids a capability.
	zeroBound := "a bound must be positive, and leaving the entry out forbids its capability"
	for name, a := range c.Allowances {
		if a.Units.Exhausted() {
			return invalid("allowances", fmt.Sprintf("entry %q has units bounded at 0; %s", name, zeroBound))
		}
		if !a.Units.Bounded || !a.Units.Valid() {
			return invalid("allowances", fmt.Sprintf("entry %q needs bounded positive units", name))
		}
		if a.CostMicros.Exhausted() {
			return invalid("allowances", fmt.Sprintf("entry %q has costMicros bounded at 0; a bound must be positive; "+
				"for no cost cap write it unbounded with value 0, and to forbid the capability leave the entry out", name))
		}
		if !a.CostMicros.Valid() {
			return invalid("allowances", fmt.Sprintf("entry %q needs costMicros bounded and positive, "+
				"or unbounded with value 0", name))
		}
	}
	if _, err := maxDuration(c.MaxDuration); err != nil {
		return invalid("maxDuration", "must be a positive Go duration such as \"8h\", or omitted for no cap")
	}
	if c.MaxCheckpointBytes <= 0 || c.MaxCheckpointBytes > 256<<20 {
		return invalid("maxCheckpointBytes", "must be between 1 and 268435456")
	}
	return validateWork(c, invalid)
}

// validateWork checks the settings for remote work: the work token, its cap
// and the retention bound.
func validateWork(c serverConfig, invalid func(field, rule string) error) error {
	if len(c.Repositories)+len(c.Projects) > 0 && c.WorkTokenFile == "" {
		return invalid("workTokenFile", "is required with repositories or projects")
	}
	if c.WorkTokenFile != "" {
		limit, _ := maxDuration(c.MaxDuration)
		d, err := maxDuration(c.WorkTokenMaxDuration)
		if err != nil || d == 0 {
			return invalid("workTokenMaxDuration", "is required with workTokenFile: a positive Go duration such as \"2h\" "+
				"that caps work submitted with the work token")
		}
		if limit > 0 && d > limit {
			return invalid("workTokenMaxDuration", "must not exceed maxDuration")
		}
	}
	if c.RetainedBytes != 0 && c.RetainedBytes < 2*c.MaxCheckpointBytes {
		return invalid("retainedBytes", "must be at least twice maxCheckpointBytes, or omitted for the default")
	}
	return nil
}

// maxDuration reads the executor's cap on a launch's deadline. Omitted is no
// cap: launches may have any deadline or none. Set, every launch must have a
// deadline within it (ADR 0056).
func maxDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, errors.New("maxDuration must be a positive duration")
	}
	return d, nil
}

func run(args []string) error {
	flags := flag.NewFlagSet("session-profile", flag.ContinueOnError)
	path := flags.String("config", "", "administrator configuration JSON file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *path == "" {
		return errors.New("use session-profile --config FILE")
	}
	fixed, err := readConfig(*path)
	if err != nil {
		return err
	}
	if err = validateConfig(fixed); err != nil {
		return err
	}
	duration, err := maxDuration(fixed.MaxDuration)
	if err != nil {
		return err
	}
	restConfig, err := config.GetConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err = api.AddToScheme(scheme); err != nil {
		return err
	}
	if err = corev1.AddToScheme(scheme); err != nil {
		return err
	}
	kube, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	clients, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	budgetNamespace := cmp.Or(fixed.BudgetNamespace, placement.DefaultBudgetNamespace)
	if err = preflight(context.Background(), clients, fixed.Namespace, budgetNamespace,
		cmp.Or(fixed.GatewayUser, defaultGatewayUser)); err != nil {
		return err
	}
	backend, err := placement.Open(placement.Config{
		Harness: fixed.Harness, Kube: kube, RESTConfig: restConfig, Namespace: fixed.Namespace,
		BudgetNamespace: fixed.BudgetNamespace, TemplateName: fixed.TemplateName, Principal: fixed.Principal,
		Directory: fixed.Directory, Name: fixed.PlacementName,
		InstructionDigest: fixed.InstructionDigest, Allowances: fixed.Allowances,
		MaxDuration: duration, MaxCheckpointBytes: fixed.MaxCheckpointBytes, Log: os.Stderr,
		RemoteControl: fixed.RemoteControl, NoAccountAccess: fixed.AccountAccess != nil && !*fixed.AccountAccess,
	})
	if err != nil {
		return err
	}
	defer func() { _ = backend.Close() }()
	home, err := homeAuthorizer(fixed, restConfig)
	if err != nil {
		return err
	}
	// Stops carried on after their requests end hold the placement's and the
	// coordinator's locks, so shutdown drains them before the deferred
	// closes run.
	stops := &profile.Stops{}
	placementConfig := profile.Config{
		Harness: fixed.Harness, Principal: fixed.Principal, Authorizer: home, Placement: fixed.PlacementName,
		InstructionDigest: fixed.InstructionDigest, Allowances: fixed.Allowances,
		MaxDuration: duration, MaxCheckpointBytes: fixed.MaxCheckpointBytes, Backend: backend, Profiles: backend,
		Stops: stops,
	}
	var handler http.Handler
	if len(fixed.Repositories)+len(fixed.Projects) == 0 {
		if handler, err = profile.NewHandler(placementConfig); err != nil {
			return err
		}
	} else {
		workDuration, _ := maxDuration(fixed.WorkTokenMaxDuration)
		// The executor owns its sessions through the coordinator (ADR 0057),
		// whose only placement is this executor's own. Deferred calls close
		// the owner first, then the coordinator, then the placement.
		coordinator, openErr := session.Open(filepath.Join(fixed.Directory, "sessions"),
			map[string]session.Placement{fixed.PlacementName: backend}, fixed.MaxCheckpointBytes)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = coordinator.Close() }()
		owner, openErr := work.Open(work.Config{
			Directory: filepath.Join(fixed.Directory, "work"), Principal: fixed.Principal,
			Harness: fixed.Harness, Placement: fixed.PlacementName,
			InstructionDigest: fixed.InstructionDigest, Allowances: fixed.Allowances,
			MaxDuration: duration, WorkTokenMaxDuration: workDuration, MaxCheckpointBytes: fixed.MaxCheckpointBytes,
			RetainedBytes: fixed.RetainedBytes,
			Repositories:  fixed.Repositories, TemplateName: fixed.TemplateName, Projects: fixed.Projects,
			Coordinator: coordinator, Profiles: backend, Terminal: backend, Log: os.Stderr, Stops: stops,
		})
		if openErr != nil {
			return openErr
		}
		defer func() { _ = owner.Close() }()
		taskToken, readErr := os.ReadFile(fixed.WorkTokenFile)
		if readErr != nil {
			return readErr
		}
		// The placement protocol refuses the executions the owner's
		// coordinator journals: only their owner takes a step on them.
		if handler, err = work.NewExecutorHandler(owner, strings.TrimSpace(string(taskToken)), placementConfig); err != nil {
			return err
		}
	}
	server := &http.Server{
		Addr: fixed.Listen, Handler: handler, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13},
		ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServeTLS(fixed.CertificateFile, fixed.KeyFile) }()
	select {
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		return shutdown(server, stops, profile.StopBound, os.Stderr)
	}
}

// shutdown stops accepting requests, gives those in flight
// profile.ShutdownRequestGrace and then closes their connections,
// attachments included. Stops the executor carries on after their requests
// ended survive that: shutdown waits up to drain for them to reach their
// outcome, then interrupts any still running and waits profile.DrainTail
// for them to let go of their locks, so the placement and coordinator close
// cleanly. A stop still holding one then, typically queued on a lock that
// does not heed cancellation, would keep those closes waiting until the
// kubelet's kill, so shutdown exits at once instead: the locks are file
// locks the system releases, and every step a stop records is safe to stop
// at. The Pod's terminationGracePeriodSeconds must exceed the sum for a stop
// in flight to finish rather than be killed.
func shutdown(server *http.Server, stops *profile.Stops, drain time.Duration, log io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), profile.ShutdownRequestGrace)
	err := server.Shutdown(ctx)
	cancel()
	if err != nil {
		_ = server.Close()
	}
	ctx, cancel = context.WithTimeout(context.Background(), drain)
	defer cancel()
	switch drainErr := stops.Drain(ctx); {
	case errors.Is(drainErr, profile.ErrStopsLeftRunning):
		_, _ = fmt.Fprintf(log, "Exited without closing the placement: %v after %s at shutdown; "+
			"repeat each stop to finish it\n", drainErr, drain+profile.DrainTail)
		exit(1)
	case drainErr != nil:
		_, _ = fmt.Fprintf(log, "Interrupted stops still running after %s at shutdown; "+
			"repeat each stop to finish it\n", drain)
	}
	return err
}

// exit ends the process without running deferred closes; tests replace it.
var exit = os.Exit

// homeAuthorizer decides the home principal: a caller whose Kubernetes
// identity a TokenReview authenticates and RBAC allows to use this executor.
func homeAuthorizer(fixed serverConfig, restConfig *rest.Config) (profile.Authorizer, error) {
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	return remote.NewReviewer(kube, fixed.Namespace, fixed.PlacementName)
}
