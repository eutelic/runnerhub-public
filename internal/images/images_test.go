package images

import "testing"

func TestPinnedImage(t *testing.T) {
	d := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := ValidatePinned("registry.example:5000/team/runner@sha256:" + d); err != nil {
		t.Fatal(err)
	}
	if ValidatePinned("ghcr.io/actions/actions-runner:latest") == nil {
		t.Fatal("tag-only image must not be accepted as pinned")
	}
}

func TestDefaultRunnerImageIsImmutable(t *testing.T) {
	if err := ValidatePinned(DefaultRunnerImage); err != nil {
		t.Fatalf("default runner image is not pinned: %v", err)
	}
}

func TestUpgradeLegacyDefault(t *testing.T) {
	got, changed := UpgradeLegacyDefault(LegacyDefaultRunnerImage)
	if !changed || got != DefaultRunnerImage {
		t.Fatalf("got=%q changed=%v", got, changed)
	}
	for retired := range retiredDefaultRunnerImages {
		if err := ValidatePinned(retired); err != nil || retired == DefaultRunnerImage {
			t.Fatalf("%q must be an earlier pinned default: %v", retired, err)
		}
		if got, changed := UpgradeLegacyDefault(retired); !changed || got != DefaultRunnerImage {
			t.Fatalf("%q: got=%q changed=%v", retired, got, changed)
		}
		// Only the exact built-in image is replaced, never a mirror or a copy.
		mirror := "registry.example/" + retired
		if got := ReplaceRetired(mirror); got != mirror {
			t.Fatalf("mirror was replaced: %q", got)
		}
	}
	custom := "ghcr.io/acme/custom:latest"
	got, changed = UpgradeLegacyDefault(custom)
	if changed || got != custom {
		t.Fatalf("custom image was unexpectedly migrated: got=%q changed=%v", got, changed)
	}
}
