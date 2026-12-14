package ast

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
	langgo "github.com/odvcencio/gotreesitter/grammars/go"
)

func newGoLanguageSpec() *languageSpec {
	return &languageSpec{
		language: LangGo,
		exts:     []string{".go"},
		loadRaw:  langgo.Language,
		extract: func(root *gotreesitter.Node, lang *gotreesitter.Language, _ string, src []byte) (string, []Symbol) {
			return extractGoSymbols(root, lang, src)
		},
		isTestFile: func(_, base string) bool {
			return strings.HasSuffix(base, "_test.go")
		},
	}
}

func extractGoSymbols(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, []Symbol) {
	var pkgName string
	var syms []Symbol

	n := root.NamedChildCount()
	for i := 0; i < n; i++ {
		child := root.NamedChild(i)
		if child == nil {
			continue
		}
		switch child.Type(lang) {
		case "package_clause":
			name := extractGoPackageName(child, lang, src)
			if name != "" {
				if pkgName == "" {
					pkgName = name
				}
				syms = append(syms, Symbol{
					Kind:      KindPackage,
					Name:      name,
					Signature: "package " + name,
					Exported:  true,
					StartLine: startLine(child),
					EndLine:   endLine(child),
				})
			}

		case "function_declaration":
			name := fieldText(child, "name", lang, src)
			if name == "" {
				continue
			}
			syms = append(syms, Symbol{
				Kind:      KindFunction,
				Name:      name,
				Signature: cleanSignature(child, lang, src),
				Exported:  isGoExported(name),
				StartLine: startLine(child),
				EndLine:   endLine(child),
			})

		case "method_declaration":
			name := fieldText(child, "name", lang, src)
			if name == "" {
				continue
			}
			parent := extractGoReceiverType(child.ChildByFieldName("receiver", lang), lang, src)
			syms = append(syms, Symbol{
				Kind:      KindMethod,
				Name:      name,
				Parent:    parent,
				Signature: cleanSignature(child, lang, src),
				Exported:  isGoExported(name),
				StartLine: startLine(child),
				EndLine:   endLine(child),
			})

		case "type_declaration":
			syms = append(syms, extractGoTypeDecl(child, lang, src)...)
		}
	}

	return pkgName, syms
}

func extractGoPackageName(clause *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for i := 0; i < clause.NamedChildCount(); i++ {
		c := clause.NamedChild(i)
		if c != nil && c.Type(lang) == "package_identifier" {
			return cloneNodeText(c, src)
		}
	}
	return ""
}

func extractGoReceiverType(recv *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if recv == nil {
		return ""
	}
	for i := 0; i < recv.NamedChildCount(); i++ {
		param := recv.NamedChild(i)
		if param == nil || param.Type(lang) != "parameter_declaration" {
			continue
		}
		typeNode := param.ChildByFieldName("type", lang)
		if typeNode == nil {
			continue
		}
		return unwrapGoTypeName(typeNode, lang, src)
	}
	return ""
}

func unwrapGoTypeName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	cur := n
	for depth := 0; cur != nil && depth < maxASTWalkDepth; depth++ {
		switch cur.Type(lang) {
		case "type_identifier":
			return cloneNodeText(cur, src)
		case "pointer_type":
			if cur.NamedChildCount() == 0 {
				break
			}
			cur = cur.NamedChild(0)
			continue
		case "generic_type":
			t := cur.ChildByFieldName("type", lang)
			if t == nil {
				break
			}
			cur = t
			continue
		}
		break
	}
	if cur == nil {
		return ""
	}
	raw := strings.TrimSpace(sliceBoundedUTF8(src, cur.StartByte(), cur.EndByte()))
	raw = strings.TrimLeft(raw, "*")
	if idx := strings.IndexByte(raw, '['); idx > 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}

func extractGoTypeDecl(decl *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []Symbol {
	var syms []Symbol
	for i := 0; i < decl.NamedChildCount(); i++ {
		spec := decl.NamedChild(i)
		if spec == nil {
			continue
		}
		specType := spec.Type(lang)
		if specType != "type_spec" && specType != "type_alias" {
			continue
		}
		name := fieldText(spec, "name", lang, src)
		if name == "" {
			continue
		}
		typeNode := spec.ChildByFieldName("type", lang)
		kind := KindType
		var stopBefore *gotreesitter.Node
		if typeNode != nil {
			switch typeNode.Type(lang) {
			case "struct_type":
				kind = KindStruct
				stopBefore = findGoTypeBodyStart(typeNode, lang, "field_declaration_list")
			case "interface_type":
				kind = KindInterface
				stopBefore = findGoTypeBodyStart(typeNode, lang, "{")
			}
		}

		sig := "type " + cleanSignatureHeader(spec, stopBefore, src)
		syms = append(syms, Symbol{
			Kind:      kind,
			Name:      name,
			Signature: truncateSignature(sig),
			Exported:  isGoExported(name),
			StartLine: startLine(spec),
			EndLine:   endLine(spec),
		})

		if kind == KindInterface && typeNode != nil {
			syms = append(syms, extractGoInterfaceMethods(typeNode, name, lang, src)...)
		}
	}
	return syms
}

func findGoTypeBodyStart(typeNode *gotreesitter.Node, lang *gotreesitter.Language, childType string) *gotreesitter.Node {
	if typeNode == nil || lang == nil {
		return nil
	}
	for i := 0; i < typeNode.ChildCount(); i++ {
		c := typeNode.Child(i)
		if c == nil {
			continue
		}
		if t := c.Type(lang); t == childType || t == "{" {
			return c
		}
	}
	return nil
}

func extractGoInterfaceMethods(ifaceNode *gotreesitter.Node, ifaceName string, lang *gotreesitter.Language, src []byte) []Symbol {
	var syms []Symbol
	for i := 0; i < ifaceNode.NamedChildCount(); i++ {
		elem := ifaceNode.NamedChild(i)
		if elem == nil {
			continue
		}
		switch elem.Type(lang) {
		case "method_elem", "method_spec":
			name := fieldText(elem, "name", lang, src)
			if name == "" {
				continue
			}
			syms = append(syms, Symbol{
				Kind:      KindMethod,
				Name:      name,
				Parent:    ifaceName,
				Signature: cleanSignatureHeader(elem, nil, src),
				Exported:  isGoExported(name),
				StartLine: startLine(elem),
				EndLine:   endLine(elem),
			})
		}
	}
	return syms
}

func isGoExported(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return r != utf8.RuneError && unicode.IsUpper(r)
}
