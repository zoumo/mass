// Command validate-harness checks the directory boundary of local Markdown links.
package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"go.yaml.in/yaml/v3"
	"golang.org/x/net/html"
)

func main() {
	if err := checkHarness("harness"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func checkHarness(dir string) error {
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	md := goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()
	return filepath.WalkDir(root, func(source string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || filepath.Ext(source) != ".md" {
			return err
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		body, sources := splitFrontmatter(data)
		for _, raw := range sources {
			if err := checkTarget(root, source, raw, raw); err != nil {
				return err
			}
		}

		// Goldmark preserves the source spelling of Markdown destinations.
		check := func(raw []byte) error {
			return checkTarget(root, source, string(raw), string(util.URLEscape(raw, true)))
		}
		ctx := parser.NewContext()
		doc := md.Parse(text.NewReader(body), parser.WithContext(ctx))
		for _, ref := range ctx.References() {
			if err := check(ref.Destination()); err != nil {
				return err
			}
		}
		return ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
			if entering {
				switch n := node.(type) {
				case *ast.Link:
					return ast.WalkContinue, check(n.Destination)
				case *ast.Image:
					return ast.WalkContinue, check(n.Destination)
				case *ast.AutoLink:
					return ast.WalkContinue, check(n.URL(body))
				case *ast.RawHTML:
					return ast.WalkContinue, checkHTML(root, source, n.Segments.Value(body))
				case *ast.HTMLBlock:
					raw := n.Lines().Value(body)
					if n.HasClosure() {
						raw = append(raw, n.ClosureLine.Value(body)...)
					}
					return ast.WalkContinue, checkHTML(root, source, raw)
				}
			}
			return ast.WalkContinue, nil
		})
	})
}

func checkHTML(root, source string, raw []byte) error {
	tokens := html.NewTokenizer(bytes.NewReader(raw))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return nil
		case html.StartTagToken, html.SelfClosingTagToken:
			tag := tokens.Token()
			for _, attr := range tag.Attr {
				if tag.Data == "a" && attr.Key == "href" || tag.Data == "img" && attr.Key == "src" {
					if err := checkTarget(root, source, attr.Val, attr.Val); err != nil {
						return err
					}
				}
			}
		}
	}
}

func splitFrontmatter(data []byte) ([]byte, []string) {
	body := strings.TrimPrefix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\uFEFF")
	header, ok := strings.CutPrefix(body, "---\n")
	if !ok {
		return []byte(body), nil
	}
	header, rest, found := strings.Cut(header+"\n", "\n---\n")
	if !found {
		return []byte(body), nil
	}

	// Other fields and source shapes have no bearing on the directory boundary.
	var metadata struct {
		Sources []any
	}
	_ = yaml.Unmarshal([]byte(header), &metadata)
	var refs []string
	for _, item := range metadata.Sources {
		fields, _ := item.(map[string]any)
		if resource, ok := fields["resource"].(string); ok {
			refs = append(refs, resource)
		}
	}
	return []byte(rest), refs
}

func checkTarget(root, source, raw, destination string) error {
	target := localPath(destination)
	if target == "" {
		return nil
	}
	target = filepath.FromSlash(target)
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(source), target)
	}
	if _, escapes := resolveTarget(root, target, make(map[string]bool)); escapes {
		return fmt.Errorf("%s: link %q resolves outside harness", source, raw)
	}
	return nil
}

func localPath(destination string) string {
	u, err := url.Parse(strings.TrimSpace(destination))
	if err != nil {
		return ""
	}
	if u.Scheme == "file" {
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return ""
		}
		if u.Opaque != "" { // file:relative/path
			target, _ := url.PathUnescape(u.Opaque)
			return target
		}
		return u.Path
	}
	if u.Scheme != "" || u.Host != "" {
		return ""
	}
	return u.Path
}

// Resolve the existing symlinks in a path without requiring its target to exist.
func resolveTarget(root, target string, visiting map[string]bool) (string, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil || !filepath.IsLocal(rel) {
		return target, true
	}
	current := root
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		link, err := os.Readlink(current)
		if err != nil {
			continue
		}
		if visiting[current] {
			return "", false // A cycle has no resolved target.
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(current), link)
		}
		visiting[current] = true
		resolved, escapes := resolveTarget(root, link, visiting)
		delete(visiting, current)
		if escapes || resolved == "" {
			return resolved, escapes
		}
		current = resolved
	}
	return current, false
}
