package facts

import "testing"

func TestModuleQualifiedNameKeepsMojoSuffixForOtherLanguages(t *testing.T) {
	if got := ModuleQualifiedName("src/entry.mojo"); got != "src.entry.mojo" {
		t.Fatalf("module name = %q, want historical name src.entry.mojo", got)
	}
}
