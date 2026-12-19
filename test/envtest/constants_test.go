/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package envtest

import (
	"context"
	"fmt"
	"sync/atomic"
)

// Shared constants used across envtest test files to satisfy goconst lint rules.
const (
	testRuntimeName         = "codex"
	testPolicyName          = "sre"
	testEgressModule        = "go-modules"
	testSproozDemoNamespace = "sproozi-demo"
	testPodsResource        = "pods"
)

const testMCPCapability = "mcp.docs"

// lostGatewayHost is a gateway host whose lookup times out unless
// lostGatewayFound is set.
const lostGatewayHost = "sproozi-gatewy.sproozi-system.svc"

// lostGatewayLookups counts the lookups of lostGatewayHost.
var (
	lostGatewayFound   atomic.Bool
	lostGatewayLookups atomic.Int32
)

// testGatewayResolver stands in for the controller's DNS lookup of the gateway
// Service, which does not exist in envtest. Like a real lookup that times out,
// one of lostGatewayHost names a new source port each time.
func testGatewayResolver(_ context.Context, host string) (string, error) {
	if host == lostGatewayHost && !lostGatewayFound.Load() {
		return "", fmt.Errorf("lookup %s on 10.96.0.10:53: read udp 10.244.0.5:%d->10.96.0.10:53: i/o timeout",
			host, 40000+lostGatewayLookups.Add(1))
	}
	return "10.96.0.42", nil
}
