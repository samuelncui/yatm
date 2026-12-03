package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

type messageOneofInfo struct {
	messageName   string
	oneofFieldGo  string
	interfaceName string
	methodName    string
}

type parsedFile struct {
	path     string
	messages map[string]messageOneofInfo
	wrappers map[string][]wrapperInfo
	declared map[string]bool
}

type wrapperInfo struct {
	parentMessage string
	wrapperType   string
	fieldName     string
	fieldType     string
}

func main() {
	entityDir, err := resolveEntityDir()
	if err != nil {
		panic(err)
	}

	pbFiles, err := findPbGoFiles(entityDir)
	if err != nil {
		panic(err)
	}
	// A variant type used by several oneofs can pack into only one of them.
	parsed := make([]parsedFile, 0, len(pbFiles))
	uses := map[string]int{}
	for _, path := range pbFiles {
		messageInfos, wrapperInfos, declared, err := parsePbGoFile(path)
		if err != nil {
			panic(err)
		}
		parsed = append(parsed, parsedFile{path, messageInfos, wrapperInfos, declared})
		for name, variants := range wrapperInfos {
			if _, ok := messageInfos[name]; !ok {
				continue
			}
			for _, variant := range variants {
				uses[variant.fieldType]++
			}
		}
	}
	for _, file := range parsed {
		base := strings.TrimSuffix(filepath.Base(file.path), ".pb.go")
		outputPath := filepath.Join(entityDir, base+".oneof_gen.go")
		packs := func(variantType string) bool {
			return uses[variantType] < 2 || file.declared[strings.TrimPrefix(variantType, "*")]
		}
		output, err := renderOneofCode(file.messages, file.wrappers, packs)
		if err != nil {
			panic(err)
		}
		if len(output) == 0 {
			if err := os.Remove(outputPath); err != nil && !os.IsNotExist(err) {
				panic(err)
			}
			continue
		}
		if err := os.WriteFile(outputPath, output, 0o644); err != nil {
			panic(err)
		}
	}
}

func resolveEntityDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("cannot resolve current file path")
	}
	return filepath.Dir(filepath.Dir(file)), nil
}

func findPbGoFiles(entityDir string) ([]string, error) {
	var results []string
	err := filepath.WalkDir(entityDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".pb.go") {
			results = append(results, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(results)
	return results, nil
}

// parsePbGoFile also reports the message types the file declares, so a oneof variant declared in
// another file can be told apart.
func parsePbGoFile(path string) (map[string]messageOneofInfo, map[string][]wrapperInfo, map[string]bool, error) {
	// Discover generated messages and variants without type-checking the entire package.
	messageInfos := map[string]messageOneofInfo{}
	wrapperInfos := map[string][]wrapperInfo{}
	declared := map[string]bool{}
	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, nil, nil, err
	}

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			structType, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				continue
			}
			declared[typeSpec.Name.Name] = true

			if info, ok := extractMessageOneofInfo(typeSpec.Name.Name, structType); ok {
				if _, exists := messageInfos[info.messageName]; !exists {
					messageInfos[info.messageName] = info
				}
			}
			if info, ok := extractWrapperInfo(typeSpec.Name.Name, structType, fset); ok {
				wrapperInfos[info.parentMessage] = append(wrapperInfos[info.parentMessage], info)
			}
		}
	}

	for name := range wrapperInfos {
		// Scalar or repeated-type variants require their native discriminator, not type-only packing.
		seen := map[string]bool{}
		for _, variant := range wrapperInfos[name] {
			if !strings.HasPrefix(variant.fieldType, "*") || seen[variant.fieldType] {
				delete(messageInfos, name)
				break
			}
			seen[variant.fieldType] = true
		}
		sort.Slice(wrapperInfos[name], func(i, j int) bool {
			return wrapperInfos[name][i].wrapperType < wrapperInfos[name][j].wrapperType
		})
	}

	return messageInfos, wrapperInfos, declared, nil
}

func extractMessageOneofInfo(typeName string, structType *ast.StructType) (messageOneofInfo, bool) {
	for _, field := range structType.Fields.List {
		tag, ok := parseStructTag(field.Tag)
		if !ok {
			continue
		}
		if tag.Get("protobuf_oneof") == "" {
			continue
		}
		if len(field.Names) == 0 {
			continue
		}
		oneofFieldGo := field.Names[0].Name
		interfaceName := "Oneof" + typeName
		methodName := "isOneof" + typeName
		return messageOneofInfo{
			messageName:   typeName,
			oneofFieldGo:  oneofFieldGo,
			interfaceName: interfaceName,
			methodName:    methodName,
		}, true
	}
	return messageOneofInfo{}, false
}

func extractWrapperInfo(typeName string, structType *ast.StructType, fset *token.FileSet) (wrapperInfo, bool) {
	if structType.Fields == nil || len(structType.Fields.List) != 1 {
		return wrapperInfo{}, false
	}
	field := structType.Fields.List[0]
	if len(field.Names) == 0 {
		return wrapperInfo{}, false
	}
	tag, ok := parseStructTag(field.Tag)
	if !ok {
		return wrapperInfo{}, false
	}
	if !hasOneofOption(tag.Get("protobuf")) {
		return wrapperInfo{}, false
	}

	fieldName := field.Names[0].Name
	parent := strings.TrimSuffix(typeName, "_"+fieldName)
	if parent == typeName {
		return wrapperInfo{}, false
	}

	return wrapperInfo{
		parentMessage: parent,
		wrapperType:   typeName,
		fieldName:     fieldName,
		fieldType:     exprString(fset, field.Type),
	}, true
}

func parseStructTag(tag *ast.BasicLit) (reflect.StructTag, bool) {
	if tag == nil {
		return "", false
	}
	raw, err := strconv.Unquote(tag.Value)
	if err != nil {
		return "", false
	}
	return reflect.StructTag(raw), true
}

func hasOneofOption(protoTag string) bool {
	if protoTag == "" {
		return false
	}
	parts := strings.Split(protoTag, ",")
	for _, part := range parts {
		if part == "oneof" {
			return true
		}
	}
	return false
}

func exprString(fset *token.FileSet, expr ast.Expr) string {
	var buf bytes.Buffer
	_ = printer.Fprint(&buf, fset, expr)
	return buf.String()
}

// renderOneofCode writes one file's helpers. A variant type has one Pack and one ToOneof, so packs
// reports whether this file's oneofs get them; when several oneofs use one type, they belong to the
// oneof in the file that declares it, and the others get their interface and Unpack only.
func renderOneofCode(messages map[string]messageOneofInfo, wrappers map[string][]wrapperInfo, packs func(string) bool) ([]byte, error) {
	var messageNames []string
	for name := range messages {
		if len(wrappers[name]) == 0 {
			continue
		}
		messageNames = append(messageNames, name)
	}
	sort.Strings(messageNames)
	if len(messageNames) == 0 {
		return nil, nil
	}

	var buf bytes.Buffer
	buf.WriteString("package entity\n\n")

	for _, name := range messageNames {
		msg := messages[name]
		wrappersForMsg := wrappers[name]
		buf.WriteString("type " + msg.interfaceName + " interface {\n\t" + msg.methodName + "()\n}\n\n")
		for _, wrapper := range wrappersForMsg {
			buf.WriteString("func (x " + wrapper.fieldType + ") " + msg.methodName + "() {}\n\n")
		}

		buf.WriteString("func (x *" + msg.messageName + ") Unpack() " + msg.interfaceName + " {\n")
		buf.WriteString("\tswitch param := x." + msg.oneofFieldGo + ".(type) {\n")
		for _, wrapper := range wrappersForMsg {
			buf.WriteString("\tcase *" + wrapper.wrapperType + ":\n")
			buf.WriteString("\t\treturn param." + wrapper.fieldName + "\n")
		}
		buf.WriteString("\tdefault:\n\t\treturn nil\n\t}\n}\n\n")

		for _, wrapper := range wrappersForMsg {
			if !packs(wrapper.fieldType) {
				continue
			}
			buf.WriteString("func (p " + wrapper.fieldType + ") Pack() *" + msg.messageName + " {\n")
			buf.WriteString("\treturn &" + msg.messageName + "{\n")
			buf.WriteString("\t\t" + msg.oneofFieldGo + ": &" + wrapper.wrapperType + "{\n")
			buf.WriteString("\t\t\t" + wrapper.fieldName + ": p,\n")
			buf.WriteString("\t\t},\n")
			buf.WriteString("\t}\n}\n\n")

			buf.WriteString("func (p " + wrapper.fieldType + ") ToOneof() " + msg.interfaceName + " {\n")
			buf.WriteString("\treturn p\n")
			buf.WriteString("}\n\n")
		}
	}

	return format.Source(buf.Bytes())
}
