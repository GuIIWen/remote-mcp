package desktop

import "testing"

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
