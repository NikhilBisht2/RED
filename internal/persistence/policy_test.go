package persistence

import "testing"

func TestFsyncPolicyRoundTrip(t *testing.T) {
	for _, p := range []FsyncPolicy{FsyncEverySec, FsyncAlways, FsyncNo} {
		got, err := ParseFsyncPolicy(p.String())
		if err != nil || got != p {
			t.Errorf("Parse(%q) = %v, %v; want %v", p.String(), got, err, p)
		}
	}
}

func TestParseFsyncPolicyRejectsUnknown(t *testing.T) {
	for _, bad := range []string{"", "Always", "every", "yes", "1"} {
		if _, err := ParseFsyncPolicy(bad); err == nil {
			t.Errorf("ParseFsyncPolicy(%q) must fail", bad)
		}
	}
}

func TestFsyncPolicyZeroValueIsInvalid(t *testing.T) {
	var p FsyncPolicy
	if p == FsyncEverySec || p == FsyncAlways || p == FsyncNo {
		t.Fatal("the zero value must not be a valid policy")
	}
	if got := p.String(); got == "" {
		t.Error("String of an invalid policy should still describe it")
	}
}
