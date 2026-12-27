package usertext

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDescribeGivesTheTextAndThenTheChain(t *testing.T) {
	full := With(errors.New("target has no space"), "The Media is full. Load another Media to continue.")
	wrapped := fmt.Errorf("copy failed, path=%q, %w", "a/b", full)
	require.ErrorIs(t, wrapped, full)
	require.EqualError(t, wrapped, `copy failed, path="a/b", target has no space`)
	require.Equal(t, "The Media is full. Load another Media to continue.\nDetails: "+wrapped.Error(), Describe(wrapped))

	// The outermost text knows most about the operation; an error without one reads as its chain.
	require.Equal(t, "Load %d.\nDetails: "+wrapped.Error(), Describe(With(wrapped, "Load %d.")))
	require.Equal(t, "Load 2.\nDetails: x", Describe(With(errors.New("x"), "Load %d.", 2)))
	require.Equal(t, "plain", Describe(errors.New("plain")))

	// In a join, an error without a text does not hide the text beside it.
	require.Equal(t, "Do this.\nDetails: marker\nx", Describe(errors.Join(errors.New("marker"), With(errors.New("x"), "Do this."))))

	// A message keeps both parts on its way through another program.
	received := fmt.Errorf("call failed, %w", Received(Describe(wrapped)))
	require.Equal(t, "The Media is full. Load another Media to continue.\nDetails: call failed, "+wrapped.Error(), Describe(received))
	require.Equal(t, "plain", Describe(Received("plain")))
}

// Every text has the form the error message rules set: whole sentences of at most 20 words, each
// starting with a capital letter and ending with a full stop.
func TestTextsAreWholeShortSentences(t *testing.T) {
	texts := userTexts(t, "..", "../../cmd")
	require.Greater(t, len(texts), 200)
	sentence := regexp.MustCompile(`^[A-Z%].*[^.]$`)
	for text, position := range texts {
		require.True(t, strings.HasSuffix(text, "."), "%s: no full stop: %s", position, text)
		require.NotContains(t, text, ";", position)
		for _, part := range strings.Split(strings.TrimSuffix(text, "."), ". ") {
			require.Regexp(t, sentence, part, position)
			require.LessOrEqual(t, len(strings.Fields(part)), 20, "%s: %s", position, part)
		}
	}
}

// userTexts collects the literal texts of With calls and UserText methods, and the constants they name.
func userTexts(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	files, constants, named, found := token.NewFileSet(), map[string]string{}, map[string]string{}, map[string]string{}
	literal := func(node ast.Expr) (string, bool) {
		value, ok := node.(*ast.BasicLit)
		if !ok || value.Kind != token.STRING {
			return "", false
		}
		text, err := strconv.Unquote(value.Value)
		require.NoError(t, err)
		return text, true
	}
	take := func(node ast.Expr) {
		position := files.Position(node.Pos()).String()
		if text, ok := literal(node); ok {
			if text != "" {
				found[text] = position
			}
			return
		}
		if selector, ok := node.(*ast.SelectorExpr); ok {
			node = selector.Sel
		}
		if name, ok := node.(*ast.Ident); ok {
			named[name.Name] = position
		}
	}
	for _, root := range roots {
		require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.ValueSpec:
					for index, value := range node.Values {
						if text, ok := literal(value); ok {
							constants[node.Names[index].Name] = text
						}
					}
				case *ast.CallExpr:
					if selector, ok := node.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "With" && len(node.Args) >= 2 {
						if owner, ok := selector.X.(*ast.Ident); ok && owner.Name == "usertext" {
							take(node.Args[1])
						}
					}
				case *ast.FuncDecl:
					if node.Name.Name != "UserText" {
						return true
					}
					ast.Inspect(node, func(inner ast.Node) bool {
						if result, ok := inner.(*ast.ReturnStmt); ok && len(result.Results) == 1 {
							if _, ok := literal(result.Results[0]); ok {
								take(result.Results[0])
							}
						}
						return true
					})
				}
				return true
			})
			return nil
		}))
	}
	for name, position := range named {
		require.Contains(t, constants, name, position)
		found[constants[name]] = position
	}
	return found
}
