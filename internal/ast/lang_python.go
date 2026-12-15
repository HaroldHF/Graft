package ast

import (
	"path"
	"strings"

	"github.com/odvcencio/gotreesitter"
	langpython "github.com/odvcencio/gotreesitter/grammars/python"
)

func newPythonLanguageSpec() *languageSpec {
	return &languageSpec{
		language:       LangPython,
		exts:           []string{".py"},
		loadRaw:        langpython.Language,
		defaultPackage: pythonModuleFromPath,
		extract: func(root *gotreesitter.Node, lang *gotreesitter.Language, relPath string, src []byte) (string, []Symbol) {
			return pythonModuleFromPath(relPath), extractPythonSymbols(root, lang, src)
		},
		isTestFile: func(_, base string) bool {
			return (strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
				strings.HasSuffix(base, "_test.py")
		},
	}
}

func extractPythonSymbols(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []Symbol {
	var syms []Symbol
	walkPythonBlock(root, lang, src, "", 0, &syms)
	return syms
}

func walkPythonBlock(block *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent string, depth int, out *[]Symbol) {
	if block == nil || depth > maxASTWalkDepth {
		return
	}
	for i := 0; i < block.NamedChildCount(); i++ {
		child := block.NamedChild(i)
		if child == nil {
			continue
		}
		switch child.Type(lang) {
		case "decorated_definition":
			def := child.ChildByFieldName("definition", lang)
			if def != nil {
				extractPythonDef(def, lang, src, parent, depth+1, out)
			}
		case "class_definition", "function_definition":
			extractPythonDef(child, lang, src, parent, depth+1, out)
		}
	}
}

func extractPythonDef(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent string, depth int, out *[]Symbol) {
	if node == nil || depth > maxASTWalkDepth {
		return
	}
	switch node.Type(lang) {
	case "class_definition":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		*out = append(*out, Symbol{
			Kind:      KindClass,
			Name:      name,
			Parent:    parent,
			Signature: cleanPythonSignature(node, lang, src),
			Exported:  !strings.HasPrefix(name, "_"),
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})
		if body := node.ChildByFieldName("body", lang); body != nil {
			walkPythonBlock(body, lang, src, qualifyParent(parent, name), depth+1, out)
		}

	case "function_definition":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		kind := KindFunction
		if parent != "" {
			kind = KindMethod
		}
		*out = append(*out, Symbol{
			Kind:      kind,
			Name:      name,
			Parent:    parent,
			Signature: cleanPythonSignature(node, lang, src),
			Exported:  !strings.HasPrefix(name, "_"),
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})
	}
}

func pythonModuleFromPath(relPath string) string {
	clean := path.Clean(strings.ReplaceAll(relPath, `\`, "/"))
	if strings.EqualFold(path.Ext(clean), ".py") {
		clean = clean[:len(clean)-len(".py")]
	}
	clean = strings.TrimSuffix(clean, "/__init__")
	if clean == "__init__" || clean == "." || clean == "" {
		return ""
	}
	return strings.ReplaceAll(clean, "/", ".")
}

// cleanPythonSignature extracts a concise single-line Python def/class header
// using the AST body boundary (stopping at the header's terminating ':' token
// so trailing comments and whitespace before the body are excluded). If the
// tree is malformed and has no body node, it falls back to the first line.
func cleanPythonSignature(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if node == nil {
		return ""
	}
	sb := node.StartByte()
	eb := node.EndByte()
	if eb < sb || int(eb) > len(src) {
		return ""
	}

	var body *gotreesitter.Node
	if lang != nil {
		body = node.ChildByFieldName("body", lang)
	}

	if body != nil && body.StartByte() >= sb && body.StartByte() <= eb {
		headerEnd := body.StartByte()
		var colonEnd uint32
		foundColon := false
		for i := 0; i < node.ChildCount(); i++ {
			c := node.Child(i)
			if c == nil {
				continue
			}
			if c.StartByte() >= headerEnd {
				break
			}
			if c.Type(lang) == ":" && c.EndByte() <= headerEnd {
				colonEnd = c.EndByte()
				foundColon = true
			}
		}
		if foundColon {
			return truncateSignature(collapseSpaces(sliceBoundedUTF8(src, sb, colonEnd)))
		}
		segment := strings.TrimSpace(sliceBoundedUTF8(src, sb, headerEnd))
		if idx := strings.LastIndexByte(segment, ':'); idx >= 0 {
			segment = segment[:idx+1]
		}
		return truncateSignature(collapseSpaces(segment))
	}

	segment := sliceBoundedUTF8(src, sb, eb)
	if nl := strings.IndexByte(segment, '\n'); nl >= 0 {
		segment = segment[:nl]
	}
	return truncateSignature(collapseSpaces(segment))
}
