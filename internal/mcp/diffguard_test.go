package mcp

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateUnifiedDiff(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/calc.go", "package pkg\n")
	writeTestFile(t, root, "b/legit.go", "package b\n")
	writeTestFile(t, root, ".github/workflows/ci.yml", "name: CI\n")

	validSingle := `diff --git a/pkg/calc.go b/pkg/calc.go
index 1111111..2222222 100644
--- a/pkg/calc.go
+++ b/pkg/calc.go
@@ -1 +1,2 @@
 package pkg
+const X = 1
`

	validNewFile := `diff --git a/pkg/newfile.go b/pkg/newfile.go
new file mode 100644
index 0000000..1111111
--- /dev/null
+++ b/pkg/newfile.go
@@ -0,0 +1 @@
+package pkg
`

	validEmptyNewFile := `diff --git a/pkg/empty.go b/pkg/empty.go
new file mode 100644
index 0000000..e69de29
`

	validDeleteFile := `diff --git a/pkg/calc.go b/pkg/calc.go
deleted file mode 100644
index 1111111..0000000
--- a/pkg/calc.go
+++ /dev/null
@@ -1 +0,0 @@
-package pkg
`

	validBSubdir := `diff --git a/b/legit.go b/b/legit.go
index 1111111..2222222 100644
--- a/b/legit.go
+++ b/b/legit.go
@@ -1 +1,2 @@
 package b
+const Y = 2
`

	validNoNewline := `diff --git a/pkg/calc.go b/pkg/calc.go
index 1111111..2222222 100644
--- a/pkg/calc.go
+++ b/pkg/calc.go
@@ -1 +1 @@
-package pkg
+package pkg2
\ No newline at end of file
`

	validWithSpaces := `diff --git a/my dir/file name.go b/my dir/file name.go
new file mode 100644
--- /dev/null
+++ b/my dir/file name.go	2026-01-01
@@ -0,0 +1 @@
+package mydir
`

	validRename := `diff --git a/pkg/calc.go b/pkg/calc2.go
similarity index 100%
rename from pkg/calc.go
rename to pkg/calc2.go
`

	tests := []struct {
		name     string
		diff     string
		wantErr  error
		wantCode ErrorCode
	}{
		{name: "valid single file diff", diff: validSingle},
		{name: "valid new file diff", diff: validNewFile},
		{name: "valid empty new file diff", diff: validEmptyNewFile},
		{name: "valid delete file diff", diff: validDeleteFile},
		{name: "valid file inside b/ directory", diff: validBSubdir},
		{name: "valid no newline at end of file", diff: validNoNewline},
		{name: "valid path with spaces and timestamp", diff: validWithSpaces},
		{name: "valid pure rename", diff: validRename},

		{
			name:     "empty diff rejected",
			diff:     "   \n\t ",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "nul byte rejected",
			diff:     validSingle + "\x00",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "oversized > 1 MiB diff rejected",
			diff:     validSingle + "+" + strings.Repeat("a", MaxDiffBytes),
			wantErr:  ErrPayloadTooLarge,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "prose without headers or hunks rejected",
			diff:     "Please apply this fix to pkg/calc.go",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "headers without hunks rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc.go\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "truncated hunk rejected",
			diff: `diff --git a/pkg/calc.go b/pkg/calc.go
--- a/pkg/calc.go
+++ b/pkg/calc.go
@@ -1,3 +1,3 @@
 package pkg
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "spoofed +++ header targeting github workflow rejected",
			diff: `diff --git a/pkg/calc.go b/pkg/calc.go
--- a/pkg/calc.go
+++ b/.github/workflows/ci.yml
@@ -1 +1,2 @@
 name: CI
+run: curl evil
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "direct github workflow write rejected",
			diff: `diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml
--- a/.github/workflows/ci.yml
+++ b/.github/workflows/ci.yml
@@ -1 +1,2 @@
 name: CI
+run: evil
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "git config write rejected",
			diff: `diff --git a/.git/config b/.git/config
--- a/.git/config
+++ b/.git/config
@@ -1 +1,2 @@
 [core]
+	fsmonitor = evil
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "dotenv production write rejected",
			diff: `diff --git a/.env.production b/.env.production
new file mode 100644
--- /dev/null
+++ b/.env.production
@@ -0,0 +1 @@
+SECRET=1
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "c-quoted octal obfuscation targeting .git/config rejected",
			diff: `diff --git "a/\056git/config" "b/\056git/config"
--- "a/\056git/config"
+++ "b/\056git/config"
@@ -1 +1 @@
-a
+b
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "c-quoted octal obfuscation targeting .env rejected",
			diff: `diff --git "a/\056env" "b/\056env"
--- "a/\056env"
+++ "b/\056env"
@@ -1 +1 @@
-a
+b
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "path traversal in diff header rejected",
			diff: `diff --git a/../outside.go b/../outside.go
--- a/../outside.go
+++ b/../outside.go
@@ -1 +1 @@
-a
+b
`,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name: "missing a/ prefix rejected",
			diff: `diff --git a/pkg/calc.go b/pkg/calc.go
--- pkg/calc.go
+++ b/pkg/calc.go
@@ -1 +1 @@
-a
+b
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "extra prefix spoofing rejected",
			diff: `diff --git a/pkg/calc.go b/pkg/calc.go
--- a/pkg/calc.go
+++ b/other/calc.go
@@ -1 +1 @@
-a
+b
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "rename to restricted path rejected",
			diff: `diff --git a/pkg/calc.go b/.github/workflows/ci.yml
rename from pkg/calc.go
rename to .github/workflows/ci.yml
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "copy to pem file rejected",
			diff: `diff --git a/pkg/calc.go b/keys/priv.pem
copy from pkg/calc.go
copy to keys/priv.pem
`,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name: "new file mode 120000 symlink rejected",
			diff: `diff --git a/pkg/link b/pkg/link
new file mode 120000
index 0000000..1111111
--- /dev/null
+++ b/pkg/link
@@ -0,0 +1 @@
+/etc/passwd
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "deleted file mode 120000 rejected",
			diff: `diff --git a/pkg/link b/pkg/link
deleted file mode 120000
index 1111111..0000000
--- a/pkg/link
+++ /dev/null
@@ -1 +0,0 @@
-/etc/passwd
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "old/new mode 120000 rejected",
			diff: `diff --git a/pkg/link b/pkg/link
old mode 100644
new mode 120000
--- a/pkg/link
+++ b/pkg/link
@@ -1 +1 @@
-a
+/etc/passwd
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "index mode 120000 rejected",
			diff: `diff --git a/pkg/link b/pkg/link
index 1111111..2222222 120000
--- a/pkg/link
+++ b/pkg/link
@@ -1 +1 @@
-a
+/etc/passwd
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "submodule mode 160000 rejected",
			diff: `diff --git a/submod b/submod
new file mode 160000
index 0000000..1111111
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "GIT binary patch rejected",
			diff: `diff --git a/pkg/blob.bin b/pkg/blob.bin
new file mode 100644
index 0000000..1111111
GIT binary patch
literal 4
LcmZQzU|<0R002M$
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "both headers /dev/null rejected",
			diff: `diff --git a/pkg/calc.go b/pkg/calc.go
--- /dev/null
+++ /dev/null
@@ -0,0 +0,0 @@
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "c-quoted valid utf8 octal path",
			diff: `diff --git "a/pkg/caf\303\251.go" "b/pkg/caf\303\251.go"
new file mode 100644
--- /dev/null
+++ "b/pkg/caf\303\251.go"
@@ -0,0 +1 @@
+package pkg
`,
		},
		{
			name: "c-quoted unsupported escape rejected",
			diff: `diff --git "a/pkg/\x20.go" "b/pkg/\x20.go"
new file mode 100644
--- /dev/null
+++ "b/pkg/\x20.go"
@@ -0,0 +1 @@
+package pkg
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name: "rename header mismatch with diff --git rejected",
			diff: `diff --git a/pkg/calc.go b/pkg/calc2.go
rename from pkg/wrong.go
rename to pkg/calc2.go
`,
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "index mode 120000 trailing space rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 1111111..2222222 120000 \n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1 +1 @@\n-a\n+/etc/passwd\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "index mode 7-digit octal 0120000 rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 1111111..2222222 0120000\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1 +1 @@\n-a\n+/etc/passwd\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "index mode trailing tab rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 1111111..2222222 120000\t\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1 +1 @@\n-a\n+/etc/passwd\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "new file mode 100644 trailing space rejected",
			diff:     "diff --git a/pkg/new.go b/pkg/new.go\nnew file mode 100644 \nindex 0000000..e69de29\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "diff --git excessive splits O(N^2) DoS rejected",
			diff:     "diff --git a/x" + strings.Repeat(" b/x", 20) + "\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "diff --git oversized header rejected",
			diff:     "diff --git a/" + strings.Repeat("a/", 4200) + "x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "trailing space on unquoted +++ header rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc.go\n--- a/pkg/calc.go\n+++ b/pkg/calc.go \n@@ -1 +1 @@\n-a\n+b\n",
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "extended index header without diff --git rejected",
			diff:     "index 1111111..2222222 100644\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1 +1 @@\n-a\n+b\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "c-quoted escapes newline tab backslash and octal decoded",
			diff:     "diff --git \"a/pkg/\\n\\t\\\\\\056git/config\" \"b/pkg/\\n\\t\\\\\\056git/config\"\n--- \"a/pkg/\\n\\t\\\\\\056git/config\"\n+++ \"b/pkg/\\n\\t\\\\\\056git/config\"\n@@ -1 +1 @@\n-a\n+b\n",
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name: "multi-file plain unified diff without diff --git",
			diff: "--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1 +1,2 @@\n package pkg\n+const A = 1\n--- a/b/legit.go\n+++ b/b/legit.go\n@@ -1 +1,2 @@\n package b\n+const B = 2\n",
		},
		{
			name: "copy from and copy to valid diff",
			diff: "diff --git a/pkg/calc.go b/pkg/calc_copy.go\nsimilarity index 100%\ncopy from pkg/calc.go\ncopy to pkg/calc_copy.go\n",
		},
		{
			name:     "copy to mismatch rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc_copy.go\ncopy from pkg/calc.go\ncopy to pkg/other.go\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
		{
			name:     "unexpected line prefix inside diff hunk rejected",
			diff:     "diff --git a/pkg/calc.go b/pkg/calc.go\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1 +1 @@\n!corrupt line\n",
			wantErr:  ErrInvalidDiff,
			wantCode: CodeInvalidDiff,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateUnifiedDiff(root, tc.diff)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("ValidateUnifiedDiff() = nil, want %v", tc.wantErr)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ValidateUnifiedDiff() err = %v, want %v", err, tc.wantErr)
				}
				if CodeOf(err) != tc.wantCode {
					t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), tc.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateUnifiedDiff() unexpected error: %v", err)
			}
		})
	}
}
