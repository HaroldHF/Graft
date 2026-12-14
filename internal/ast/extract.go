package ast

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
)

const (
	maxASTWalkDepth    = 256
	maxSignatureLength = 240
)

// extractFileSymbols walks root and copies all extracted metadata into
// self-contained Go strings so the caller may safely call tree.Release()
// immediately afterward and allow src to be garbage collected.
func extractFileSymbols(root *gotreesitter.Node, lang *gotreesitter.Language, language Language, relPath string, src []byte) (pkgName string, symbols []Symbol) {
	if root == nil || lang == nil {
		return "", nil
	}

	spec, ok := lookupLanguageSpec(language)
	if !ok || spec.extract == nil {
		return "", nil
	}
	pkgName, symbols = spec.extract(root, lang, relPath, src)

	sort.SliceStable(symbols, func(i, j int) bool {
		return symbolLess(symbols[i], symbols[j])
	})

	return pkgName, symbols
}

func symbolLess(a, b Symbol) bool {
	if a.StartLine != b.StartLine {
		return a.StartLine < b.StartLine
	}
	if a.EndLine != b.EndLine {
		return a.EndLine < b.EndLine
	}
	if a.Parent != b.Parent {
		return a.Parent < b.Parent
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.Signature < b.Signature
}

func qualifyParent(parent, name string) string {
	if parent == "" {
		return name
	}
	if name == "" {
		return parent
	}
	return parent + "." + name
}

func fieldText(node *gotreesitter.Node, field string, lang *gotreesitter.Language, src []byte) string {
	if node == nil {
		return ""
	}
	return cloneNodeText(node.ChildByFieldName(field, lang), src)
}

func cloneNodeText(node *gotreesitter.Node, src []byte) string {
	if node == nil {
		return ""
	}
	sb := node.StartByte()
	eb := node.EndByte()
	if eb < sb || int(eb) > len(src) {
		return ""
	}
	return string(src[sb:eb])
}

func startLine(node *gotreesitter.Node) int {
	return int(node.StartPoint().Row) + 1
}

func endLine(node *gotreesitter.Node) int {
	return int(node.EndPoint().Row) + 1
}

// sliceBoundedUTF8 copies up to maxScanBytes from src[sb:eb] without splitting
// a multi-byte UTF-8 rune, returning an independent Go string.
func sliceBoundedUTF8(src []byte, sb, eb uint32) string {
	if eb < sb || int(eb) > len(src) {
		return ""
	}
	const maxScanBytes = 1024
	if eb-sb > maxScanBytes {
		eb = sb + maxScanBytes
		for eb > sb && !utf8.RuneStart(src[eb]) {
			eb--
		}
	}
	return string(src[sb:eb])
}

// cleanSignature extracts a concise single-line declaration header from node,
// stopping before its "body" child when present, or collapsing the full bounded
// node span for body-less declarations.
func cleanSignature(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if node == nil {
		return ""
	}
	var body *gotreesitter.Node
	if lang != nil {
		body = node.ChildByFieldName("body", lang)
	}
	return cleanSignatureHeader(node, body, src)
}

// cleanSignatureHeader extracts a concise single-line declaration header from
// node. When stopBefore is non-nil and falls within node's byte span, the
// signature stops at stopBefore.StartByte(); otherwise the full bounded node
// span is collapsed onto one line.
func cleanSignatureHeader(node, stopBefore *gotreesitter.Node, src []byte) string {
	if node == nil {
		return ""
	}
	sb := node.StartByte()
	eb := node.EndByte()
	if eb < sb || int(eb) > len(src) {
		return ""
	}
	if stopBefore != nil && stopBefore.StartByte() >= sb && stopBefore.StartByte() <= eb {
		eb = stopBefore.StartByte()
	}
	return truncateSignature(collapseSpaces(sliceBoundedUTF8(src, sb, eb)))
}

func collapseSpaces(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func truncateSignature(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxSignatureLength {
		return strings.Clone(s)
	}
	// Truncate cleanly at a UTF-8 rune boundary.
	cutoff := maxSignatureLength - 3
	for cutoff > 0 && !utf8.RuneStart(s[cutoff]) {
		cutoff--
	}
	return s[:cutoff] + "..."
}
