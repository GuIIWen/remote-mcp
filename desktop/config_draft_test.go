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
