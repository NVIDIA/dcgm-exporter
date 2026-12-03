/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package dcgmfieldfile reads the field-name tables from go-dcgm source.
package dcgmfieldfile

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
)

// Tables holds the current and legacy names and their numeric field IDs.
type Tables struct {
	Current map[string]int
	Legacy  map[string]int
}

// Read parses go-dcgm's generated const_fields.go and requires a current field table.
func Read(path string) (Tables, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		return Tables{}, fmt.Errorf("parse go-dcgm field definitions: %w", err)
	}

	tables := map[string]map[string]int{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			if err := readFieldIDTable(spec.(*ast.ValueSpec), tables); err != nil {
				return Tables{}, fmt.Errorf("read go-dcgm field definitions %s: %w", path, err)
			}
		}
	}

	if len(tables["dcgmFields"]) == 0 {
		return Tables{}, fmt.Errorf("go-dcgm field definitions %s have no dcgmFields table", path)
	}

	return Tables{Current: tables["dcgmFields"], Legacy: tables["legacyDCGMFields"]}, nil
}

// readFieldIDTable stores the dcgmFields or legacyDCGMFields map literal of a
// var declaration in tables. Other declarations are ignored.
func readFieldIDTable(spec *ast.ValueSpec, tables map[string]map[string]int) error {
	for i, ident := range spec.Names {
		if (ident.Name != "dcgmFields" && ident.Name != "legacyDCGMFields") || i >= len(spec.Values) {
			continue
		}
		literal, ok := spec.Values[i].(*ast.CompositeLit)
		if !ok {
			return fmt.Errorf("%s is not a map literal", ident.Name)
		}

		table := make(map[string]int, len(literal.Elts))
		for _, element := range literal.Elts {
			name, id, err := fieldIDEntry(element)
			if err != nil {
				return fmt.Errorf("%s: %w", ident.Name, err)
			}
			table[name] = id
		}
		tables[ident.Name] = table
	}
	return nil
}

// fieldIDEntry reads one `"NAME": ID` entry of a field ID map literal.
func fieldIDEntry(element ast.Expr) (string, int, error) {
	pair, ok := element.(*ast.KeyValueExpr)
	if !ok {
		return "", 0, errors.New("entry is not a key-value pair")
	}

	key, keyOK := pair.Key.(*ast.BasicLit)
	value, valueOK := pair.Value.(*ast.BasicLit)
	if !keyOK || !valueOK || key.Kind != token.STRING || value.Kind != token.INT {
		return "", 0, errors.New("entry is not a string name and an integer ID")
	}

	name, err := strconv.Unquote(key.Value)
	if err != nil {
		return "", 0, fmt.Errorf("field name %s: %w", key.Value, err)
	}

	id, err := strconv.Atoi(value.Value)
	if err != nil {
		return "", 0, fmt.Errorf("field %s ID %s: %w", name, value.Value, err)
	}

	return name, id, nil
}
