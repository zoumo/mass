package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHarnessBoundaries(t *testing.T) {
	cases := []struct {
		name, source, markdown, outside string
	}{
		{"root link", "root.md", "[guide](../outside.md)", "../outside.md"},
		{"nested link", "a/b/page.md", "[guide](../../../outside.md#heading)", "../../../outside.md#heading"},
		{"image", "a/page.md", "![diagram](../../outside.svg)", "../../outside.svg"},
		{"reference", "a/page.md", "[guide][doc]\n\n[doc]: ../../guide.md", "../../guide.md"},
		{"unused definition", "a/page.md", "[doc]: ../../unused.md", "../../unused.md"},
		{"footnote", "root.md", "Design[^ref].\n\n[^ref]: See [guide](../outside.md).", "../outside.md"},
		{"image definition", "a/page.md", "![drawing][img]\n\n[img]: ../../photo.png", "../../photo.png"},
		{"code label", "root.md", "[`go build`](../build.md)", "../build.md"},
		{"encoded path", "root.md", "[guide](%2e%2e/a%20b.md)", "%2e%2e/a%20b.md"},
		{"inline HTML", "a/page.md", "See <a href='../../outside.md'>guide</a>.", "../../outside.md"},
		{"block HTML", "a/page.md", "<div>\n<img src=\"../../image.png\" />\n</div>", "../../image.png"},
		{"source", "a/page.md", "---\r\nsources:\r\n  - resource: ../../outside.md\r\n---\r\n", "../../outside.md"},
		{"single source", "a/page.md", "---\nsources: {resource: ../../outside.md}\n---", "../../outside.md"},
		{"mixed source shapes", "root.md", "---\nsources: [42, {}, {resource: ../outside.md}]\n---", "../outside.md"},
		{"bundle-root relative", "a/b/page.md", "[x](/other/page.md)", ""},
		{"bundle-root escape", "a/b/page.md", "[x](/../outside.md)", "/../outside.md"},
		{"absolute file URL", "root.md", "[x](file:///outside.md)", "file:///outside.md"},
		{"local file URL", "root.md", "[guide](file:../guide.md)", "file:../guide.md"},
		{"allowed links", "a/b/page.md", `---
sources:
  - resource: https://example.invalid/spec
  - resource: 项目负责人讨论记录
  - resource: ../../missing.md#unknown
  - resource: "#unknown"
  - resource: ["../../../../not-a-link"]
unrelated: ../../../not-a-source
---
[neighbor](sibling.md#unknown) [parent](../../missing.md) [fragment](#unknown)
[URL](https://example.invalid/a) [mail](mailto:dev@example.invalid) ![image](//example.invalid/image.png)
<a href="../guide.md">Guide</a>
`, ""},
		{"code examples", "root.md", "    [indent](../x)\n\n```md\n[ref]: ../y\n<a href='../html'>doc</a>\n```\n\n`![inline](../z)`", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newHarness(t)
			source := filepath.Join(root, tc.source)
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			require.NoError(t, os.WriteFile(source, []byte(tc.markdown), 0o600))
			err := checkHarness(t.Context(), root)
			if tc.outside == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, source)
			require.ErrorContains(t, err, tc.outside)
		})
	}
}

func TestOnlyMarkdownFiles(t *testing.T) {
	root := newHarness(t)
	for _, ext := range []string{".tsp", ".html", ".svg", ".json", ".go", ".markdown"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, "source"+ext), []byte("[example](../outside)"), 0o600))
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	require.NoError(t, os.WriteFile(outside, []byte("[guide](../outside)"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "alias.md")))
	require.NoError(t, checkHarness(t.Context(), root))
}

func TestSymlinkTargets(t *testing.T) {
	root := newHarness(t)
	require.NoError(t, os.Mkdir(filepath.Join(root, "nested"), 0o755))
	require.NoError(t, os.Symlink("nested", filepath.Join(root, "inside")))
	require.ErrorContains(t, checkHarness(t.Context(), filepath.Join(root, "inside")), "must be the harness directory")
	require.NoError(t, os.Symlink("../absent", filepath.Join(root, "outside")))
	source := filepath.Join(root, "page.md")
	require.NoError(t, os.WriteFile(source, []byte("[x](inside/missing.md)"), 0o600))
	require.NoError(t, checkHarness(t.Context(), root))
	require.NoError(t, os.WriteFile(source, []byte("[x](outside/missing.md)"), 0o600))
	require.ErrorContains(t, checkHarness(t.Context(), root), "outside/missing.md")
}

func newHarness(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	require.NoError(t, exec.CommandContext(t.Context(), "git", "init", "-q", repo).Run())
	root := filepath.Join(repo, "harness")
	require.NoError(t, os.Mkdir(root, 0o755))
	return root
}

func TestHarnessGitIgnores(t *testing.T) {
	root := newHarness(t)
	page := []byte("[guide](../outside.md)")
	require.NoError(t, os.WriteFile(filepath.Join(root, "tracked.md"), page, 0o600))
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", root, "add", "--", "tracked.md").Run())
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.md\nnode_modules/\n!keep.md\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "ignored.md"), page, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "node_modules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "node_modules", "keep.md"), []byte("[guide](../../outside.md)"), 0o600))
	require.ErrorContains(t, checkHarness(t.Context(), root), "tracked.md")
	require.NoError(t, os.Remove(filepath.Join(root, "tracked.md")))
	require.NoError(t, checkHarness(t.Context(), root))
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.md"), page, 0o600))
	require.ErrorContains(t, checkHarness(t.Context(), root), "keep.md")
}
