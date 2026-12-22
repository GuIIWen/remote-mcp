package desktop

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseSSHTargetsTextAndMerge(t *testing.T) {
	raw := "\xef\xbb\xbf# comment line\r\n" +
		"\r\n" +
		"10.0.0.1\r\n" +
		"10.0.0.2:2222 # inline comment\r\n" +
		"root@10.0.0.3\r\n" +
		"ubuntu@10.0.0.4:22022\r\n" +
		"gpu01 10.0.0.5\r\n" +
		"gpu02,root@10.0.0.6:2222\r\n" +
		"gpu03=10.0.0.7\r\n" +
		"gpu04 10.0.0.8:22\r\n" +
		"10.0.0.1\r\n" // duplicate

	targets, errs := ParseSSHTargetsText(raw)
	if len(errs) != 0 {
		t.Fatalf("unexpected parse errors: %v", errs)
	}
	if len(targets) != 8 {
		t.Fatalf("len(targets) = %d, want 8: %+v", len(targets), targets)
	}
	if targets[0].Alias != "10.0.0.1" || targets[0].Host != "10.0.0.1" || targets[0].Port != 0 || targets[0].User != "" {
		t.Fatalf("targets[0] = %+v", targets[0])
	}
	if targets[1].Alias != "10.0.0.2" || targets[1].Port != 2222 {
		t.Fatalf("targets[1] = %+v", targets[1])
	}
	if targets[2].User != "root" || targets[2].Host != "10.0.0.3" {
		t.Fatalf("targets[2] = %+v", targets[2])
	}
	if targets[3].User != "ubuntu" || targets[3].Host != "10.0.0.4" || targets[3].Port != 22022 {
		t.Fatalf("targets[3] = %+v", targets[3])
	}
	if targets[4].Alias != "gpu01" || targets[4].Host != "10.0.0.5" {
		t.Fatalf("targets[4] = %+v", targets[4])
	}
	if targets[5].Alias != "gpu02" || targets[5].User != "root" || targets[5].Host != "10.0.0.6" || targets[5].Port != 2222 {
		t.Fatalf("targets[5] = %+v", targets[5])
	}
	if targets[6].Alias != "gpu03" || targets[6].Host != "10.0.0.7" {
		t.Fatalf("targets[6] = %+v", targets[6])
	}
	if targets[7].Alias != "gpu04" || targets[7].Host != "10.0.0.8" || targets[7].Port != 22 {
		t.Fatalf("targets[7] = %+v, want explicit port 22", targets[7])
	}

	_, badErrs := ParseSSHTargetsText("10.0.0.1:99999\nbad host@name!\n")
	if len(badErrs) != 2 {
		t.Fatalf("expected 2 parse errors, got %v", badErrs)
	}

	merged := MergeSSHTargets(
		[]SSHKeyTarget{{Alias: "gpu01", FromCfg: true}, {Alias: "existing01", FromCfg: true}},
		targets,
	)
	if len(merged) != 9 {
		t.Fatalf("len(merged) = %d, want 9", len(merged))
	}
	if !merged[0].FromCfg || merged[0].Alias != "gpu01" {
		t.Fatalf("expected existing gpu01 to take precedence, got %+v", merged[0])
	}
}

func TestFindRouteMismatches(t *testing.T) {
	if got := ModeToVia("local-direct"); got != "direct" {
		t.Fatalf("ModeToVia(local-direct) = %q", got)
	}
	if got := ModeToVia("local-bastion"); got != "bastion" {
		t.Fatalf("ModeToVia(local-bastion) = %q", got)
	}
	if got := ModeToVia("bastion-hop"); got != "hop" {
		t.Fatalf("ModeToVia(bastion-hop) = %q", got)
	}
	if got := ModeToVia("unknown"); got != "" {
		t.Fatalf("ModeToVia(unknown) = %q", got)
	}

	existing := []ExistingNodeRoute{
		{Alias: "811-12", Via: "direct"},
		{Alias: "811-13", Via: "direct"},
		{Alias: "bw62", Via: "hop", Bastion: "zhengzhou"},
		{Alias: "tencent03", Via: "hop", Bastion: "zte"},
		{Alias: "single-hop", Via: "hop", Bastion: ""},
		{Alias: "implicit-bastion", Via: "", Bastion: "zhengzhou"},
	}

	// Mixing direct nodes + different-bastion hop node under bastion-hop/zhengzhou.
	targets := []SSHKeyTarget{
		{Alias: "811-12", FromCfg: true},
		{Alias: "811-13", Host: "42.228.13.157"}, // imported TXT matching existing alias
		{Alias: "bw62", FromCfg: true},           // matches hop + zhengzhou
		{Alias: "tencent03", FromCfg: true},      // same via=hop, different bastion zte vs zhengzhou
		{Alias: "single-hop", FromCfg: true},     // omitted bastion -> no false positive
		{Alias: "implicit-bastion", FromCfg: true},
		{Alias: "brand-new", Host: "10.0.0.99"}, // not in existing -> no mismatch
		{Alias: "811-12", FromCfg: true},        // duplicate
	}
	got := FindRouteMismatches(targets, existing, "bastion-hop", "zhengzhou")
	if len(got) != 4 {
		t.Fatalf("expected 4 mismatches, got %d: %+v", len(got), got)
	}
	if got[0].Alias != "811-12" || got[0].CurrentVia != "direct" || got[0].TargetVia != "hop" || got[0].TargetBastion != "zhengzhou" {
		t.Fatalf("unexpected mismatch[0]: %+v", got[0])
	}
	if got[1].Alias != "811-13" || got[1].CurrentVia != "direct" {
		t.Fatalf("unexpected mismatch[1]: %+v", got[1])
	}
	if got[2].Alias != "tencent03" || got[2].CurrentVia != "hop" || got[2].CurrentBastion != "zte" || got[2].TargetBastion != "zhengzhou" {
		t.Fatalf("unexpected mismatch[2]: %+v", got[2])
	}
	if got[3].Alias != "implicit-bastion" || got[3].CurrentVia != "bastion" || got[3].TargetVia != "hop" {
		t.Fatalf("unexpected mismatch[3]: %+v", got[3])
	}

	// Selecting only matching direct nodes under local-direct produces no mismatches.
	if none := FindRouteMismatches([]SSHKeyTarget{{Alias: "811-12", FromCfg: true}}, existing, "local-direct", "zhengzhou"); len(none) != 0 {
		t.Fatalf("expected no mismatches for matching direct node, got %+v", none)
	}
	// Empty Via defaults to bastion and matches local-bastion on the same bastion.
	if none := FindRouteMismatches([]SSHKeyTarget{{Alias: "implicit-bastion", FromCfg: true}}, existing, "local-bastion", "zhengzhou"); len(none) != 0 {
		t.Fatalf("expected no mismatches for matching implicit bastion node, got %+v", none)
	}
}

func TestFormatRouteMismatchWarning(t *testing.T) {
	if got := FormatRouteMismatchWarning(nil, "跳板机 → 目标（hop）", true, false); got != "" {
		t.Fatalf("expected empty warning for nil mismatches, got %q", got)
	}

	directToHop := []RouteMismatch{{
		Alias:         "811-12",
		CurrentVia:    "direct",
		TargetVia:     "hop",
		TargetBastion: "zhengzhou",
	}}
	msg := FormatRouteMismatchWarning(directToHop, "跳板机 → 目标（hop）", true, false)
	for _, want := range []string{"811-12", "direct → 将改为 hop (zhengzhou)", "address / auth / key / password", "本机 → 目标（直连 direct）"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("warning missing %q:\n%s", want, msg)
		}
	}

	noSave := FormatRouteMismatchWarning(directToHop, "跳板机 → 目标（hop）", false, false)
	if !strings.Contains(noSave, "跳板机公钥（而非本机公钥）") || strings.Contains(noSave, "将改为") {
		t.Fatalf("unexpected no-save warning:\n%s", noSave)
	}

	// Bastion-only switch between hop nodes should not claim address/key deletion from changing into hop.
	bastionSwitch := []RouteMismatch{{
		Alias:          "tencent03",
		CurrentVia:     "hop",
		CurrentBastion: "zte",
		TargetVia:      "hop",
		TargetBastion:  "zhengzhou",
	}}
	bastionMsg := FormatRouteMismatchWarning(bastionSwitch, "跳板机 → 目标（hop）", true, false)
	if !strings.Contains(bastionMsg, "hop (zte) → 将改为 hop (zhengzhou)") || strings.Contains(bastionMsg, "address / auth / key / password") {
		t.Fatalf("unexpected bastion-only switch warning:\n%s", bastionMsg)
	}

	// >10 mismatches should truncate list cleanly.
	many := make([]RouteMismatch, 12)
	for i := range many {
		many[i] = RouteMismatch{
			Alias:         fmt.Sprintf("node-%02d", i+1),
			CurrentVia:    "direct",
			TargetVia:     "hop",
			TargetBastion: "zhengzhou",
		}
	}
	manyMsg := FormatRouteMismatchWarning(many, "跳板机 → 目标（hop）", true, true)
	if !strings.Contains(manyMsg, "node-10") || strings.Contains(manyMsg, "node-11") || !strings.Contains(manyMsg, "等共 12 个节点") {
		t.Fatalf("expected truncation at 10 items:\n%s", manyMsg)
	}
}
