package ast

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	langtsx "github.com/odvcencio/gotreesitter/grammars/tsx"
	langts "github.com/odvcencio/gotreesitter/grammars/typescript"
)

func newTSLanguageSpec() *languageSpec {
	return &languageSpec{
		language: LangTypeScript,
		exts:     []string{".ts"},
		loadRaw:  langts.Language,
		extract: func(root *gotreesitter.Node, lang *gotreesitter.Language, _ string, src []byte) (string, []Symbol) {
			return "", extractTSSymbols(root, lang, src)
		},
		isTestFile: func(_, base string) bool {
			return strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".spec.ts")
		},
	}
}

func newTSXLanguageSpec() *languageSpec {
	return &languageSpec{
		language: LangTSX,
		exts:     []string{".tsx"},
		loadRaw:  langtsx.Language,
		extract: func(root *gotreesitter.Node, lang *gotreesitter.Language, _ string, src []byte) (string, []Symbol) {
			return "", extractTSSymbols(root, lang, src)
		},
		isTestFile: func(_, base string) bool {
			return strings.HasSuffix(base, ".test.tsx") || strings.HasSuffix(base, ".spec.tsx")
		},
	}
}

func extractTSSymbols(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []Symbol {
	var syms []Symbol
	walkTSNode(root, lang, src, "", false, 0, &syms)
	return syms
}

func walkTSNode(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent string, exported bool, depth int, out *[]Symbol) {
	if node == nil || depth > maxASTWalkDepth {
		return
	}

	switch node.Type(lang) {
	case "program", "statement_block":
		for i := 0; i < node.NamedChildCount(); i++ {
			walkTSNode(node.NamedChild(i), lang, src, parent, false, depth+1, out)
		}

	case "export_statement":
		for i := 0; i < node.NamedChildCount(); i++ {
			walkTSNode(node.NamedChild(i), lang, src, parent, true, depth+1, out)
		}

	case "ambient_declaration":
		for i := 0; i < node.NamedChildCount(); i++ {
			walkTSNode(node.NamedChild(i), lang, src, parent, exported, depth+1, out)
		}

	case "function_declaration", "generator_function_declaration", "function_signature":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		*out = append(*out, Symbol{
			Kind:      KindFunction,
			Name:      name,
			Parent:    parent,
			Signature: cleanSignature(node, lang, src),
			Exported:  exported,
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})

	case "class_declaration", "abstract_class_declaration":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		*out = append(*out, Symbol{
			Kind:      KindClass,
			Name:      name,
			Parent:    parent,
			Signature: cleanSignature(node, lang, src),
			Exported:  exported,
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})
		body := node.ChildByFieldName("body", lang)
		if body != nil {
			classScope := qualifyParent(parent, name)
			extractTSClassMembers(body, lang, src, classScope, exported, depth+1, out)
		}

	case "interface_declaration":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		*out = append(*out, Symbol{
			Kind:      KindInterface,
			Name:      name,
			Parent:    parent,
			Signature: cleanSignature(node, lang, src),
			Exported:  exported,
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})
		body := node.ChildByFieldName("body", lang)
		if body != nil {
			ifaceScope := qualifyParent(parent, name)
			extractTSInterfaceMembers(body, lang, src, ifaceScope, exported, out)
		}

	case "type_alias_declaration":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		*out = append(*out, Symbol{
			Kind:      KindType,
			Name:      name,
			Parent:    parent,
			Signature: cleanSignatureHeader(node, nil, src),
			Exported:  exported,
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})

	case "enum_declaration":
		name := fieldText(node, "name", lang, src)
		if name == "" {
			return
		}
		*out = append(*out, Symbol{
			Kind:      KindEnum,
			Name:      name,
			Parent:    parent,
			Signature: cleanSignature(node, lang, src),
			Exported:  exported,
			StartLine: startLine(node),
			EndLine:   endLine(node),
		})

	case "internal_module", "module":
		name := fieldText(node, "name", lang, src)
		if name != "" {
			*out = append(*out, Symbol{
				Kind:      KindModule,
				Name:      name,
				Parent:    parent,
				Signature: cleanSignature(node, lang, src),
				Exported:  exported,
				StartLine: startLine(node),
				EndLine:   endLine(node),
			})
		}
		if body := node.ChildByFieldName("body", lang); body != nil {
			walkTSNode(body, lang, src, qualifyParent(parent, name), false, depth+1, out)
		}

	case "lexical_declaration", "variable_declaration":
		extractTSFunctionVars(node, lang, src, parent, exported, out)
	}
}

func extractTSClassMembers(body *gotreesitter.Node, lang *gotreesitter.Language, src []byte, className string, classExported bool, depth int, out *[]Symbol) {
	if body == nil || depth > maxASTWalkDepth {
		return
	}
	for i := 0; i < body.NamedChildCount(); i++ {
		member := body.NamedChild(i)
		if member == nil {
			continue
		}
		switch member.Type(lang) {
		case "method_definition", "abstract_method_signature", "method_signature":
			name := fieldText(member, "name", lang, src)
			if name == "" {
				continue
			}
			*out = append(*out, Symbol{
				Kind:      KindMethod,
				Name:      name,
				Parent:    className,
				Signature: cleanSignature(member, lang, src),
				Exported:  classExported && !isTSPrivateMember(member, name, lang, src),
				StartLine: startLine(member),
				EndLine:   endLine(member),
			})
		}
	}
}

func extractTSInterfaceMembers(body *gotreesitter.Node, lang *gotreesitter.Language, src []byte, ifaceName string, ifaceExported bool, out *[]Symbol) {
	if body == nil {
		return
	}
	for i := 0; i < body.NamedChildCount(); i++ {
		member := body.NamedChild(i)
		if member == nil {
			continue
		}
		if member.Type(lang) == "method_signature" {
			name := fieldText(member, "name", lang, src)
			if name == "" {
				continue
			}
			*out = append(*out, Symbol{
				Kind:      KindMethod,
				Name:      name,
				Parent:    ifaceName,
				Signature: cleanSignatureHeader(member, nil, src),
				Exported:  ifaceExported,
				StartLine: startLine(member),
				EndLine:   endLine(member),
			})
		}
	}
}

func extractTSFunctionVars(decl *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent string, exported bool, out *[]Symbol) {
	for i := 0; i < decl.NamedChildCount(); i++ {
		v := decl.NamedChild(i)
		if v == nil || v.Type(lang) != "variable_declarator" {
			continue
		}
		val := v.ChildByFieldName("value", lang)
		if val == nil {
			continue
		}
		valType := val.Type(lang)
		if valType != "arrow_function" && valType != "function_expression" && valType != "generator_function" {
			continue
		}
		nameNode := v.ChildByFieldName("name", lang)
		if nameNode == nil || nameNode.Type(lang) != "identifier" {
			continue
		}
		name := cloneNodeText(nameNode, src)
		if name == "" {
			continue
		}
		var stopBefore *gotreesitter.Node
		if valBody := val.ChildByFieldName("body", lang); valBody != nil && valBody.Type(lang) == "statement_block" {
			stopBefore = valBody
		}
		*out = append(*out, Symbol{
			Kind:      KindFunction,
			Name:      name,
			Parent:    parent,
			Signature: cleanSignatureHeader(v, stopBefore, src),
			Exported:  exported,
			StartLine: startLine(v),
			EndLine:   endLine(v),
		})
	}
}

func isTSPrivateMember(member *gotreesitter.Node, name string, lang *gotreesitter.Language, src []byte) bool {
	if strings.HasPrefix(name, "#") || strings.HasPrefix(name, "_") {
		return true
	}
	for i := 0; i < member.NamedChildCount(); i++ {
		c := member.NamedChild(i)
		if c != nil && c.Type(lang) == "accessibility_modifier" {
			mod := strings.TrimSpace(cloneNodeText(c, src))
			if mod == "private" || mod == "protected" {
				return true
			}
		}
	}
	return false
}
