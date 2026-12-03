package cli

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"gl3/hir"
	"gl3/parser"
	"gl3/sema"
	"gl3/util"
)

const (
	severityError   = "error"
	severityWarning = "warning"
)

type CheckOpts struct {
	Path string
}

type Diagnostic struct {
	File     string     `json:"file"`
	Severity string     `json:"severity"`
	Message  string     `json:"message"`
	Range    *diagRange `json:"range,omitempty"`
}

type diagRange struct {
	Start diagPos `json:"start"`
	End   diagPos `json:"end"`
}

type diagPos struct {
	Line uint32 `json:"line"`
	Col  uint32 `json:"col"`
}

type checkResult struct {
	Diagnostics []Diagnostic  `json:"diagnostics"`
	Symbols     []fileSymbols `json:"symbols"`
}

type fileSymbols struct {
	File      string         `json:"file"`
	Structs   []structSymbol `json:"structs"`
	Functions []funcSymbol   `json:"functions"`
	Globals   []globalSymbol `json:"globals"`
	Locals    []localSymbol  `json:"locals"`
}

type typedName struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type structSymbol struct {
	Name   string      `json:"name"`
	Opaque bool        `json:"opaque"`
	Fields []typedName `json:"fields"`
	Range  *diagRange  `json:"range,omitempty"`
}

type funcSymbol struct {
	Name       string      `json:"name"`
	Params     []typedName `json:"params"`
	ReturnType string      `json:"returnType"`
	Variadic   bool        `json:"variadic"`
	Range      *diagRange  `json:"range,omitempty"`
}

type globalSymbol struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Constant bool       `json:"constant"`
	Range    *diagRange `json:"range,omitempty"`
}

type localSymbol struct {
	Function string     `json:"function"`
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Range    *diagRange `json:"range"`
	Visible  *diagRange `json:"visible"`
}

func toRange(pos *util.Position) *diagRange {
	if pos == nil {
		return nil
	}
	return &diagRange{
		Start: diagPos{Line: pos.StartLine, Col: pos.StartCol},
		End:   diagPos{Line: pos.EndLine, Col: pos.EndCol},
	}
}

func typedNames(anal *sema.Analyzer, names []hir.TypedName) []typedName {
	out := make([]typedName, len(names))
	for i, n := range names {
		out[i] = typedName{Name: n.Name, Type: anal.TypeName(n.Type)}
	}
	return out
}

func collectSymbols(file string, anal *sema.Analyzer) fileSymbols {
	fs := fileSymbols{
		File:      file,
		Structs:   []structSymbol{},
		Functions: []funcSymbol{},
		Globals:   []globalSymbol{},
		Locals:    []localSymbol{},
	}

	names := make([]string, 0, len(anal.Symbols))
	for name := range anal.Symbols {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		symbol := anal.Symbols[name]
		pos := toRange(anal.DeclPosition(symbol))
		switch id := symbol.(type) {
		case hir.StructID:
			decl := anal.Structs[id]
			fs.Structs = append(fs.Structs, structSymbol{Name: name, Opaque: decl.Opaque, Fields: typedNames(anal, decl.Fields), Range: pos})
		case hir.FunctionID:
			decl := anal.Functions[id]
			fs.Functions = append(fs.Functions, funcSymbol{
				Name:       name,
				Params:     typedNames(anal, decl.Parameters),
				ReturnType: anal.TypeName(decl.ReturnType),
				Variadic:   decl.Variadic,
				Range:      pos,
			})
		case hir.GlobalID:
			decl := anal.Globals[id]
			fs.Globals = append(fs.Globals, globalSymbol{Name: name, Type: anal.TypeName(decl.Type), Constant: decl.Constant, Range: pos})
		}
	}

	for _, local := range anal.Locals {
		fs.Locals = append(fs.Locals, localSymbol{
			Function: anal.Functions[local.Function].Name,
			Name:     local.Name,
			Type:     anal.TypeName(local.Type),
			Range:    toRange(local.Position),
			Visible:  toRange(&local.Visible),
		})
	}
	return fs
}

func newDiagnostic(file string, severity string, pos *util.Position, msg string) Diagnostic {
	return Diagnostic{File: file, Severity: severity, Message: msg, Range: toRange(pos)}
}

func RunCheckCmd(builtinFs embed.FS, stdin io.Reader, stdout io.Writer, files []string, opts *CheckOpts) (bool, error) {
	result := checkResult{Diagnostics: []Diagnostic{}, Symbols: []fileSymbols{}}
	hasErrors := false
	ctx := &buildContext{
		builtinFs: builtinFs,
		compiled:  make(map[string]*compiledModule),
		compiling: make(map[string]bool),
		failed:    make(map[string]error),
		analyzers: make(map[string]*sema.Analyzer),
		report: func(d Diagnostic) {
			if d.Severity == severityError {
				hasErrors = true
			}
			result.Diagnostics = append(result.Diagnostics, d)
		},
	}

	if len(files) == 0 {
		files = []string{"-"}
	}
	var checked []string
	for _, file := range files {
		if file == "-" {
			absPath, err := ctx.checkStdin(stdin, opts.Path)
			if err != nil {
				return false, err
			}
			checked = append(checked, absPath)
			continue
		}
		absPath, err := filepath.Abs(file)
		if err != nil {
			return false, err
		}
		input, err := os.ReadFile(absPath)
		if err != nil {
			ctx.report(newDiagnostic(absPath, severityError, nil, err.Error()))
			continue
		}
		ctx.checkModule(absPath, string(input))
		checked = append(checked, absPath)
	}

	for _, absPath := range checked {
		if anal, ok := ctx.analyzers[absPath]; ok {
			result.Symbols = append(result.Symbols, collectSymbols(absPath, anal))
		}
	}

	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(result); err != nil {
		return false, err
	}
	return hasErrors, nil
}

func (ctx *buildContext) checkStdin(stdin io.Reader, path string) (string, error) {
	input, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	if path == "" {
		path = "<stdin>"
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	ctx.checkModule(absPath, string(input))
	return absPath, nil
}

func (ctx *buildContext) checkModule(absPath string, input string) {
	_, err := ctx.compileModule(absPath, input)
	var failed *moduleFailedError
	if err != nil && !errors.As(err, &failed) {
		ctx.report(newDiagnostic(absPath, severityError, nil, err.Error()))
	}
}

func (ctx *buildContext) reportImportError(absPath string, imp *parser.ImportStatement, err error) {
	msg := fmt.Sprintf("import %q: %s", imp.Path, err)
	var failed *moduleFailedError
	if errors.As(err, &failed) {
		msg = fmt.Sprintf("import %q: imported module has errors", imp.Path)
	}
	ctx.report(newDiagnostic(absPath, severityError, imp.Position(), msg))
}
