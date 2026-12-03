package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/localsetup"
)

// sproozi service status shows the running service's outgoing proxy, which
// comes from the command that started it, by scheme, host and port only.
func TestServiceStatusShowsTheOutgoingProxy(t *testing.T) {
	const proxy = "HTTPS_PROXY http://proxy.example:3128, HTTP_PROXY unset, NO_PROXY .svc"
	var out bytes.Buffer
	serviceReport{ServiceStatus: localsetup.ServiceStatus{Running: true, PID: 42, Proxy: proxy, Log: "service.log"},
		verb: verbStatus}.text(&out)
	if !strings.Contains(out.String(), "Outgoing proxy: "+proxy+".") {
		t.Fatalf("status = %q", out.String())
	}
	out.Reset()
	serviceReport{ServiceStatus: localsetup.ServiceStatus{Proxy: proxy, Log: "service.log"}, verb: verbStatus}.text(&out)
	if strings.Contains(out.String(), "Outgoing proxy") {
		t.Fatalf("a stopped service's status names a proxy: %q", out.String())
	}
}
