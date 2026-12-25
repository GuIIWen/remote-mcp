package desktop

import (
	"strings"
	"testing"
)

func TestConfigDraftRejectsLeadingDashAlias(t *testing.T) {
	draft, err := parseDraft("[host.ok-node]\nvia = \"direct\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := draft.add(configEntry{section: "host", name: "-bad"}, configEntry{}); err == nil {
		t.Fatal("expected add to reject leading '-' host alias")
	}
	if err := draft.add(configEntry{section: "bastion", name: "-jump"}, configEntry{}); err == nil {
		t.Fatal("expected add to reject leading '-' bastion alias")
	}
	if err := draft.rename(configEntry{section: "host", name: "ok-node"}, "-renamed"); err == nil {
		t.Fatal("expected rename to reject leading '-' alias")
	}
	if err := draft.add(configEntry{section: "host", name: "good-node_1.local"}, configEntry{}); err != nil {
		t.Fatalf("valid alias rejected: %v", err)
	}
	if err := draft.rename(configEntry{section: "host", name: "ok-node"}, "ok-node-2"); err != nil {
		t.Fatalf("valid rename rejected: %v", err)
	}
}

func TestConfigDraftStructuredFormHelpers(t *testing.T) {
	if got := accessValueToLabel("read_only"); got != accessLabelReadOnly {
		t.Fatalf("read_only label = %q", got)
	}
	if got := accessValueToLabel("full"); got != accessLabelFull {
		t.Fatalf("full label = %q", got)
	}
	if got := accessValueToLabel(""); got != accessLabelFull {
		t.Fatalf("empty access label = %q", got)
	}
	if v, err := accessLabelToValue(accessLabelReadOnly); err != nil || v != "read_only" {
		t.Fatalf("accessLabelToValue read_only = %q, %v", v, err)
	}
	if v, err := accessLabelToValue(accessLabelFull); err != nil || v != "full" {
		t.Fatalf("accessLabelToValue full = %q, %v", v, err)
	}
	if _, err := accessLabelToValue("unknown"); err == nil {
		t.Fatal("expected invalid access label to fail")
	}

	draft, err := parseDraft("[bastion.b2]\nhost='h2'\n[bastion.b1]\nhost='h1'\n[host.lab]\nvia='hop'\n")
	if err != nil {
		t.Fatal(err)
	}
	if names := draft.bastionNames(); len(names) != 2 || names[0] != "b1" || names[1] != "b2" {
		t.Fatalf("bastionNames = %v", names)
	}
	if hint := viaHintText("bastion", "", 2); hint == "" || hint == viaHintText("bastion", "b1", 2) {
		t.Fatalf("expected multi-bastion warning in hint: %q", hint)
	}
	if hopHint := viaHintText("hop", "b1", 1); !strings.Contains(hopHint, "不支持密码认证") || !strings.Contains(hopHint, "bastion") {
		t.Fatalf("expected hop hint to explain passwordless requirement and bastion alternative: %q", hopHint)
	}
	if label := draft.entryLabel(configEntry{section: "host", name: "lab"}); label != "节点  lab  (hop)" {
		t.Fatalf("entryLabel = %q", label)
	}

	// Empty by default when [hosts].allowed is absent (deny all).
	if lines := draft.allowedLines(); lines != "" {
		t.Fatalf("default allowedLines = %q", lines)
	}
	// Specific patterns.
	draft.setAllowedLines(" lab* \r\n\r\n dev-1 \n")
	if lines := draft.allowedLines(); lines != "lab*\ndev-1" {
		t.Fatalf("restricted allowedLines = %q", lines)
	}
	// Empty list -> allowed = [] (deny all).
	draft.setAllowedLines("   \r\n")
	if lines := draft.allowedLines(); lines != "" {
		t.Fatalf("empty allowedLines = %q", lines)
	}
	// Wildcard "*" -> allow all; adding a new node does not redundantly append to ["*"].
	draft.setAllowedLines("*")
	if lines := draft.allowedLines(); lines != "*" {
		t.Fatalf("wildcard allowedLines = %q", lines)
	}
	if err := draft.add(configEntry{section: "host", name: "extra-node"}, configEntry{}); err != nil {
		t.Fatal(err)
	}
	if lines := draft.allowedLines(); lines != "*" {
		t.Fatalf("adding node should preserve wildcard allowlist, got %q", lines)
	}

	// skills.dirs & bool defaults.
	skillsEntry := configEntry{section: "skills"}
	if !draft.boolField(skillsEntry, "enabled", true) {
		t.Fatal("expected default enabled=true")
	}
	draft.setStringListField(skillsEntry, "dirs", "C:/skills/a\r\n\nC:/skills/b\n")
	if got := linesFromStringSlice(draft.fields(skillsEntry)["dirs"]); got != "C:/skills/a\nC:/skills/b" {
		t.Fatalf("skills dirs = %q", got)
	}
	draft.setStringListField(skillsEntry, "dirs", " \n ")
	if _, exists := draft.fields(skillsEntry)["dirs"]; exists {
		t.Fatal("expected empty skills dirs to remove key")
	}
}

func TestConfigDraftPreservesSkillsCoreAndSourcesRoundTrip(t *testing.T) {
	raw := `[daemon]
port = 8765

[hosts]
allowed = ["bw63"]

[skills]
enabled = true
core = ["experiment-manifest", "regression-evidence", "precision-triage", "sglang-pd-deploy"]
core_layers = ["infra", "methodology"]
core_categories = ["deploy"]
list_mode = "auto"

[[skills.sources]]
dir = "D:/codes/hygon/SkillHub/skills"
readonly = true
domain = "dcu"
include = ["gemm-tuning", "hcu-aiter-moe-tuning"]
layers = ["infra", "methodology"]
categories = ["deploy", "inference"]

[host.bw63]
via = "direct"
address = "10.0.0.63"
user = "tester"
`
	draft, err := parseDraft(raw)
	if err != nil {
		t.Fatalf("parseDraft failed: %v", err)
	}
	// Simulate editing another section via structured helpers, then round-trip serialize -> parseDraft.
	draft.setAllowedLines("bw63\nbw64")
	out, err := draft.serialize()
	if err != nil {
		t.Fatalf("serialize failed: %v", err)
	}
	reloaded, err := parseDraft(out)
	if err != nil {
		t.Fatalf("re-parseDraft failed: %v\nTOML:\n%s", err, out)
	}

	skillsTbl := reloaded.fields(configEntry{section: "skills"})
	if gotCore := linesFromStringSlice(skillsTbl["core"]); gotCore != "experiment-manifest\nregression-evidence\nprecision-triage\nsglang-pd-deploy" {
		t.Fatalf("skills.core lost on round-trip: got %q\nTOML:\n%s", gotCore, out)
	}
	if gotLayers := linesFromStringSlice(skillsTbl["core_layers"]); gotLayers != "infra\nmethodology" {
		t.Fatalf("skills.core_layers lost on round-trip: got %q", gotLayers)
	}
	if gotCats := linesFromStringSlice(skillsTbl["core_categories"]); gotCats != "deploy" {
		t.Fatalf("skills.core_categories lost on round-trip: got %q", gotCats)
	}
	if gotMode := configFieldValue(skillsTbl["list_mode"]); gotMode != "auto" {
		t.Fatalf("skills.list_mode lost on round-trip: got %q", gotMode)
	}
	sources, ok := skillsTbl["sources"].([]any)
	if !ok || len(sources) != 1 {
		t.Fatalf("[[skills.sources]] lost on round-trip: %#v\nTOML:\n%s", skillsTbl["sources"], out)
	}
	src0, ok := sources[0].(map[string]any)
	if !ok || src0["dir"] != "D:/codes/hygon/SkillHub/skills" || src0["readonly"] != true || src0["domain"] != "dcu" {
		t.Fatalf("[[skills.sources]][0] corrupted: %#v", src0)
	}
	if inc := linesFromStringSlice(src0["include"]); inc != "gemm-tuning\nhcu-aiter-moe-tuning" {
		t.Fatalf("[[skills.sources]][0].include lost: %q", inc)
	}
	if layers := linesFromStringSlice(src0["layers"]); layers != "infra\nmethodology" {
		t.Fatalf("[[skills.sources]][0].layers lost: %q", layers)
	}
	if cats := linesFromStringSlice(src0["categories"]); cats != "deploy\ninference" {
		t.Fatalf("[[skills.sources]][0].categories lost: %q", cats)
	}
}

func TestSyncHostEndpointForVia(t *testing.T) {
	// hop -> direct carries node into blank address while preserving node.
	addr, node := syncHostEndpointForVia("direct", "", " 42.228.13.157 ")
	if addr != "42.228.13.157" || node != " 42.228.13.157 " {
		t.Fatalf("hop->direct = (%q, %q)", addr, node)
	}
	// hop -> bastion also carries node into blank address.
	addr, node = syncHostEndpointForVia("bastion", "   ", "10.0.0.5")
	if addr != "10.0.0.5" || node != "10.0.0.5" {
		t.Fatalf("hop->bastion = (%q, %q)", addr, node)
	}
	// direct -> hop carries address into blank node while preserving address.
	addr, node = syncHostEndpointForVia("hop", " 42.228.13.157 ", "")
	if addr != " 42.228.13.157 " || node != "42.228.13.157" {
		t.Fatalf("direct->hop = (%q, %q)", addr, node)
	}
	// Non-empty target field is never overwritten in either direction.
	addr, node = syncHostEndpointForVia("direct", "1.2.3.4", "5.6.7.8")
	if addr != "1.2.3.4" || node != "5.6.7.8" {
		t.Fatalf("preserve existing address = (%q, %q)", addr, node)
	}
	addr, node = syncHostEndpointForVia("hop", "1.2.3.4", "5.6.7.8")
	if addr != "1.2.3.4" || node != "5.6.7.8" {
		t.Fatalf("preserve existing node = (%q, %q)", addr, node)
	}
}
