package envtest

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
)

// printedRow is what kubectl get prints for obj, by column; wide adds the
// columns of -o wide. The API server builds the table, and kubectl prints it.
func printedRow(t *testing.T, obj client.Object, resource string, wide bool) map[string]string {
	t.Helper()
	config := rest.CopyConfig(testConfig)
	config.GroupVersion, config.APIPath = &sprooziv1alpha1.SchemeGroupVersion, "/apis"
	config.NegotiatedSerializer = serializer.NewCodecFactory(testScheme).WithoutConversion()
	api, err := rest.RESTClientFor(config)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := api.Get().Namespace(obj.GetNamespace()).Resource(resource).Name(obj.GetName()).
		SetHeader("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io").DoRaw(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var table metav1.Table
	if err := json.Unmarshal(raw, &table); err != nil || len(table.Rows) != 1 {
		t.Fatalf("table of %s: %v: %s", resource, err, raw)
	}
	row := map[string]string{}
	for i, column := range table.ColumnDefinitions {
		if column.Priority > 0 && !wide {
			continue
		}
		if cell := table.Rows[0].Cells[i]; cell != nil {
			row[column.Name] = fmt.Sprint(cell)
		}
	}
	return row
}

// kubectl get says what each kind is for, and leads from a run to what it
// spent: -o wide prints the UID that its BudgetLedgers carry as a label.
func TestKubectlGetShowsWhatEachKindSelects(t *testing.T) {
	ns := newNamespace(t)
	pol := validAgentPolicy(ns)
	pol.Spec.MaxActiveRuns = ptr.To(int32(4))
	rt := validAgentRuntime(ns)
	rt.Spec.ClientConfig.Harness = "codex"
	run := validAgentRun("spender", ns)
	tmpl := validAgentTemplate(ns)
	for _, obj := range []client.Object{pol, rt, tmpl, run} {
		if err := testClient.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	ledger := &sprooziv1alpha1.BudgetLedger{
		ObjectMeta: metav1.ObjectMeta{Name: "ledger", Namespace: ns,
			Labels: map[string]string{"sproozi.com/run-uid": string(run.UID)}},
		Spec: sprooziv1alpha1.BudgetLedgerSpec{Account: string(run.UID) + "/model.inference", RunUID: string(run.UID),
			Capability: "model.inference", State: "{}", UnitsUsed: 48211, CostMicros: 1250, WrittenAt: metav1.Now()},
	}
	if err := testClient.Create(t.Context(), ledger); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		obj      client.Object
		resource string
		wide     bool
		want     map[string]string
	}{
		{pol, "agentpolicies", false, map[string]string{"Max Active": "4"}},
		{pol, "agentpolicies", true, map[string]string{"Capabilities": `["kubernetes.read"]`}},
		{tmpl, "agenttemplates", false, map[string]string{"Runtime": testRuntimeName, "Policy": testPolicyName}},
		{rt, "agentruntimes", false, map[string]string{"Harness": "codex"}},
		{run, "agentruns", true, map[string]string{"UID": string(run.UID)}},
		{ledger, "budgetledgers", false, map[string]string{"Run": string(run.UID), "Units": "48211", "Cost Micros": "1250"}},
	} {
		row := printedRow(t, tc.obj, tc.resource, tc.wide)
		for column, want := range tc.want {
			if strings.TrimSpace(row[column]) != want {
				t.Errorf("%s (wide %v): column %q = %q, want %q in %v", tc.resource, tc.wide, column, row[column], want, row)
			}
		}
	}

	var ledgers sprooziv1alpha1.BudgetLedgerList
	ofRun := client.MatchingLabels{"sproozi.com/run-uid": printedRow(t, run, "agentruns", true)["UID"]}
	err := testClient.List(t.Context(), &ledgers, client.InNamespace(ns), ofRun)
	if err != nil || len(ledgers.Items) != 1 {
		t.Fatalf("ledgers of the printed UID: %v, %v", ledgers.Items, err)
	}
}
