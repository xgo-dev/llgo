// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by an Apache 2.0 license.

package midway

import (
	"go/ast"
	"reflect"
)

var (
	astNodeType   = reflect.TypeFor[ast.Node]()
	astObjectType = reflect.TypeFor[*ast.Object]()
	astScopeType  = reflect.TypeFor[*ast.Scope]()
)

// cloneSyntax deep-copies an AST subtree, preserving source positions and
// recording a map from each cloned node back to its original checked node.
// Legacy parser *ast.Object and *ast.Scope pointers are cleared so the second
// type check binds fresh objects without cycles.
func cloneSyntax(node ast.Node) (ast.Node, map[ast.Node]ast.Node) {
	original := make(map[ast.Node]ast.Node)
	var copyValue func(reflect.Value) reflect.Value
	copyValue = func(v reflect.Value) reflect.Value {
		switch v.Kind() {
		case reflect.Interface:
			if v.IsNil() {
				return reflect.Zero(v.Type())
			}
			out := reflect.New(v.Type()).Elem()
			out.Set(copyValue(v.Elem()))
			return out
		case reflect.Pointer:
			if v.IsNil() || v.Type() == astObjectType || v.Type() == astScopeType {
				return reflect.Zero(v.Type())
			}
			out := reflect.New(v.Type().Elem())
			out.Elem().Set(copyValue(v.Elem()))
			if old, ok := v.Interface().(ast.Node); ok {
				original[out.Interface().(ast.Node)] = old
			}
			return out
		case reflect.Struct:
			out := reflect.New(v.Type()).Elem()
			for i := range v.NumField() {
				out.Field(i).Set(copyValue(v.Field(i)))
			}
			return out
		case reflect.Slice:
			if v.IsNil() {
				return reflect.Zero(v.Type())
			}
			out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			for i := range v.Len() {
				out.Index(i).Set(copyValue(v.Index(i)))
			}
			return out
		}
		return v
	}
	return copyValue(reflect.ValueOf(node)).Interface().(ast.Node), original
}

// rewriteAST walks root in pre-order using only Go stdlib reflection. For each
// visited ast.Node, fn returns (replacement, descend). Returning descend=false
// skips recursing into the replacement subtree.
func rewriteAST(root ast.Node, fn func(ast.Node) (ast.Node, bool)) ast.Node {
	if root == nil {
		return nil
	}
	cur, descend := fn(root)
	if !descend || cur == nil {
		return cur
	}
	rv := reflect.ValueOf(cur)
	if rv.Kind() != reflect.Pointer || rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
		return cur
	}
	sv := rv.Elem()
	for i := range sv.NumField() {
		fv := sv.Field(i)
		if !fv.CanSet() {
			continue
		}
		switch fv.Kind() {
		case reflect.Interface:
			if fv.IsNil() || !fv.Type().Implements(astNodeType) {
				continue
			}
			child, ok := fv.Interface().(ast.Node)
			if !ok {
				continue
			}
			if next := rewriteAST(child, fn); next != child && next != nil {
				nv := reflect.ValueOf(next)
				if nv.Type().AssignableTo(fv.Type()) {
					fv.Set(nv)
				}
			}
		case reflect.Pointer:
			if fv.IsNil() || fv.Type() == astObjectType || fv.Type() == astScopeType || !fv.Type().Implements(astNodeType) {
				continue
			}
			child, ok := fv.Interface().(ast.Node)
			if !ok {
				continue
			}
			if next := rewriteAST(child, fn); next != child && next != nil {
				nv := reflect.ValueOf(next)
				if nv.Type().AssignableTo(fv.Type()) {
					fv.Set(nv)
				}
			}
		case reflect.Slice:
			if fv.IsNil() || !fv.Type().Elem().Implements(astNodeType) {
				continue
			}
			for j := range fv.Len() {
				ev := fv.Index(j)
				if ev.IsNil() {
					continue
				}
				child, ok := ev.Interface().(ast.Node)
				if !ok {
					continue
				}
				if next := rewriteAST(child, fn); next != child && next != nil {
					nv := reflect.ValueOf(next)
					if nv.Type().AssignableTo(ev.Type()) {
						ev.Set(nv)
					}
				}
			}
		}
	}
	return cur
}
