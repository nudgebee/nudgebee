package tools

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"

	"nudgebee/llm/tools/core"
)

func TestVMExecuteInputFromExecutor(t *testing.T) {
	input := core.ParseNBToolCallRequestFromInput(`{"resource_id":"vm-id","command":"uname -a","datasource_id":"source-id"}`)
	resourceID, command, datasourceID := vmExecuteInput(input)
	if resourceID != "vm-id" || command != "uname -a" || datasourceID != "source-id" {
		t.Fatalf("parsed VM command = %q, %q, %q", resourceID, command, datasourceID)
	}
	input = core.ParseNBToolCallRequestFromInput(`{"resource_id":"  vm-id  ","command":"  uname -a  ","datasource_id":"  source-id  "}`)
	resourceID, command, datasourceID = vmExecuteInput(input)
	if resourceID != "vm-id" || command != "  uname -a  " || datasourceID != "source-id" {
		t.Fatalf("trimmed VM identifiers changed command: %q, %q, %q", resourceID, command, datasourceID)
	}
	input = core.ParseNBToolCallRequestFromInput(`{"resource_id":"   ","command":"   ","datasource_id":"   "}`)
	resourceID, command, datasourceID = vmExecuteInput(input)
	if resourceID != "" || strings.TrimSpace(command) != "" || datasourceID != "" {
		t.Fatalf("whitespace-only VM input = %q, %q, %q", resourceID, command, datasourceID)
	}
}

func TestVMExecuteClassifierUsesCommandField(t *testing.T) {
	prompt, err := (VMExecuteTool{}).InferToolRequestTypePrompt(nil, ToolVMExecute, `{"resource_id":"vm-id","command":"rm /tmp/file"}`)
	if err != nil || !strings.Contains(prompt, "command field") {
		t.Fatalf("classifier prompt = %q, %v", prompt, err)
	}
}

func TestSSHWriteConfirmationScopesExactOperation(t *testing.T) {
	vm := VMExecuteTool{}
	first := `{"resource_id":"vm-1","command":"systemctl restart nginx"}`
	vmKey := vm.ConfirmationKey(first)
	if vmKey != vm.ConfirmationKey(" "+first+" ") ||
		vm.ConfirmationKey(first) == vm.ConfirmationKey(`{"resource_id":"vm-2","command":"systemctl restart nginx"}`) ||
		vm.ConfirmationKey(first) == vm.ConfirmationKey(`{"resource_id":"vm-1","command":"systemctl restart nginx","datasource_id":"ssh-2"}`) ||
		vm.ConfirmationKey(first) == vm.ConfirmationKey(`{"resource_id":"vm-1","command":"rm -rf /tmp/cache"}`) {
		t.Fatal("VM approval must be stable for replay and distinct for another target or command")
	}
	if question := vm.ConfirmationQuestion(first); !strings.Contains(question, "vm-1") || !strings.Contains(question, "systemctl restart nginx") {
		t.Fatalf("VM approval question omits target or command: %q", question)
	}

	server := ServerExecuteTool{}
	serverInput := `{"instance":"vm-1","args":"systemctl restart nginx","command":"shell"}`
	if server.ConfirmationKey(serverInput) == server.ConfirmationKey(`{"instance":"vm-2","args":"systemctl restart nginx","command":"shell"}`) ||
		server.ConfirmationKey(serverInput) == server.ConfirmationKey(`{"instance":"vm-1","host_name":"192.0.2.2","args":"systemctl restart nginx","command":"shell"}`) ||
		server.ConfirmationKey(serverInput) == server.ConfirmationKey(`{"instance":"vm-1","args":"rm -rf /tmp/cache","command":"shell"}`) {
		t.Fatal("server SSH approval must be distinct for another target or command")
	}
	if question := server.ConfirmationQuestion(serverInput); !strings.Contains(question, "vm-1") || !strings.Contains(question, "systemctl restart nginx") {
		t.Fatalf("server SSH approval question omits target or command: %q", question)
	}
	prompt, err := server.InferToolRequestTypePrompt(nil, server.Name(), serverInput)
	if err != nil || !strings.Contains(prompt, "args field") {
		t.Fatalf("server SSH classifier must inspect args: %v, %q", err, prompt)
	}
}

func TestVMSSHSourceSelection(t *testing.T) {
	ip := netip.MustParseAddr("10.0.1.5")
	publicIP := netip.MustParseAddr("203.0.113.5")
	qualified := vmSSHSource{ID: "a", Name: "segment-a", Key: "local:a", Labels: []byte(`{"mode":"dynamic","allowed_hosts":["10.0.1.0/24"]}`)}
	other := vmSSHSource{ID: "b", Name: "segment-b", Key: "local:b", Labels: []byte(`{"mode":"dynamic","allowed_hosts":["10.0.2.0/24"]}`)}
	public := vmSSHSource{ID: "c", Name: "public", Key: "local:c", Labels: []byte(`{"mode":"dynamic","allowed_hosts":["203.0.113.5"]}`)}
	if got, selectedIP, err := chooseVMSSHSource([]vmSSHSource{qualified, other}, "", []netip.Addr{ip}); err != nil || got.ID != "a" || selectedIP != ip {
		t.Fatalf("selection = %q, %v", got.ID, err)
	}
	if got, selectedIP, err := chooseVMSSHSource([]vmSSHSource{qualified, public}, "c", []netip.Addr{ip, publicIP}); err != nil || got.ID != "c" || selectedIP != publicIP {
		t.Fatalf("explicit public selection = %q at %v, %v", got.ID, selectedIP, err)
	}
	if got, selectedIP, err := chooseVMSSHSource([]vmSSHSource{qualified, public}, "", []netip.Addr{ip, publicIP}); err != nil || got.ID != "a" || selectedIP != ip {
		t.Fatalf("preferred private selection = %q at %v, %v", got.ID, selectedIP, err)
	}
	if got, selectedIP, err := chooseVMSSHSource([]vmSSHSource{public}, "", []netip.Addr{ip, publicIP}); err != nil || got.ID != "c" || selectedIP != publicIP {
		t.Fatalf("public fallback = %q at %v, %v", got.ID, selectedIP, err)
	}
	if _, _, err := chooseVMSSHSource([]vmSSHSource{qualified, qualified, public}, "", []netip.Addr{ip, publicIP}); err == nil || !strings.Contains(err.Error(), "multiple") {
		t.Fatalf("overlap should be ambiguous: %v", err)
	}
	if _, _, err := chooseVMSSHSource([]vmSSHSource{qualified}, "b", []netip.Addr{ip}); err == nil || !strings.Contains(err.Error(), "not enabled and linked") {
		t.Fatalf("explicit missing datasource must fail: %v", err)
	}
	if _, _, err := chooseVMSSHSource([]vmSSHSource{qualified}, "a", []netip.Addr{publicIP}); err == nil || !strings.Contains(err.Error(), "does not permit") {
		t.Fatalf("explicit ineligible datasource must fail: %v", err)
	}
	withoutKey := qualified
	withoutKey.Key = ""
	if _, _, err := chooseVMSSHSource([]vmSSHSource{withoutKey}, "a", []netip.Addr{ip}); err == nil || !strings.Contains(err.Error(), "no datasource key") {
		t.Fatalf("explicit datasource with no key must fail: %v", err)
	}
	for _, labels := range []string{`{"mode":"dynamic"}`, `{"mode":"static","allowed_hosts":["10.0.1.5"]}`, `{"mode":"dynamic","allowed_hosts":["10.0.2.0/24"]}`} {
		if vmSSHAllows([]byte(labels), ip) {
			t.Errorf("unexpected allow for %s", labels)
		}
	}
}

func TestVMAddressRequiresInventoryAddress(t *testing.T) {
	addrs, err := vmAddresses(vmTarget{ResourceID: "vm-10.0.1.5"})
	if err != nil || len(addrs) != 1 || addrs[0].String() != "10.0.1.5" {
		t.Fatalf("addresses = %v, %v", addrs, err)
	}
	addrs, err = vmAddresses(vmTarget{ResourceID: "native-instance", Meta: []byte(`{"PrivateIpAddress":"10.0.1.5","PublicIpAddress":"203.0.113.5"}`)})
	if err != nil || len(addrs) != 2 || addrs[1].String() != "203.0.113.5" {
		t.Fatalf("private/public addresses = %v, %v", addrs, err)
	}
	if _, err := vmAddresses(vmTarget{ResourceID: "vm-invalid", Meta: []byte(`{}`)}); err == nil {
		t.Fatal("invalid inventory address should fail")
	}
}

// The same rules are copied in api-server's vm_host_snapshot; both test suites
// run this fixture, so neither copy can change alone.
func TestVMSSHTargetSharedFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/vm_ssh_target.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		InventorySQL  string `json:"inventory_sql"`
		SSHSourcesSQL string `json:"ssh_sources_sql"`
		Addresses     []struct {
			Name       string          `json:"name"`
			ResourceID string          `json:"resource_id"`
			Meta       json.RawMessage `json:"meta"`
			Want       []string        `json:"want"`
			WantError  bool            `json:"want_error"`
		} `json:"addresses"`
		Allows []struct {
			Name   string          `json:"name"`
			Labels json.RawMessage `json:"labels"`
			IP     string          `json:"ip"`
			Want   bool            `json:"want"`
		} `json:"allows"`
		Selection []struct {
			Name      string   `json:"name"`
			Addresses []string `json:"addresses"`
			Sources   []struct {
				ID     string          `json:"id"`
				Name   string          `json:"name"`
				Key    string          `json:"key"`
				Labels json.RawMessage `json:"labels"`
			} `json:"sources"`
			WantSource string `json:"want_source"`
			WantIP     string `json:"want_ip"`
			WantError  string `json:"want_error"` // "ambiguous" or "none"
		} `json:"selection"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if strings.Join(strings.Fields(vmInventoryTargetSQL), " ") != cases.InventorySQL {
		t.Errorf("VM lookup differs from the fixture:\n%s", vmInventoryTargetSQL)
	}
	if strings.Join(strings.Fields(vmSSHSourcesSQL), " ") != cases.SSHSourcesSQL {
		t.Errorf("SSH datasource lookup differs from the fixture:\n%s", vmSSHSourcesSQL)
	}
	for _, tc := range cases.Addresses {
		addrs, err := vmAddresses(vmTarget{ResourceID: tc.ResourceID, Meta: tc.Meta})
		var got []string
		for _, a := range addrs {
			got = append(got, a.String())
		}
		if (err != nil) != tc.WantError || strings.Join(got, ",") != strings.Join(tc.Want, ",") {
			t.Errorf("addresses %q: got %v, %v", tc.Name, got, err)
		}
	}
	for _, tc := range cases.Allows {
		if got := vmSSHAllows(tc.Labels, netip.MustParseAddr(tc.IP)); got != tc.Want {
			t.Errorf("allows %q: got %v", tc.Name, got)
		}
	}
	for _, tc := range cases.Selection {
		var sources []vmSSHSource
		for _, s := range tc.Sources {
			sources = append(sources, vmSSHSource{ID: s.ID, Name: s.Name, Key: s.Key, Labels: s.Labels})
		}
		var addrs []netip.Addr
		for _, a := range tc.Addresses {
			addrs = append(addrs, netip.MustParseAddr(a))
		}
		got, ip, err := chooseVMSSHSource(sources, "", addrs)
		switch tc.WantError {
		case "ambiguous":
			if err == nil || !strings.Contains(err.Error(), "multiple") {
				t.Errorf("selection %q: want ambiguous, got %v", tc.Name, err)
			}
		case "none":
			if !errors.Is(err, errNoEligibleVMSSHSource) {
				t.Errorf("selection %q: want no source, got %v", tc.Name, err)
			}
		default:
			if err != nil || got.ID != tc.WantSource || ip.String() != tc.WantIP {
				t.Errorf("selection %q: got %q at %v, %v", tc.Name, got.ID, ip, err)
			}
		}
	}
}
