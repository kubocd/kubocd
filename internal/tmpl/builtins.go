/*
Copyright 2026 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tmpl

import (
	"errors"
	"fmt"
	"reflect"
	"text/template"
)

type builtinChargeFn func(name string, strBytes, count int) error

var (
	errBadComparisonType = errors.New("invalid type for comparison")
	errNoComparison      = errors.New("missing argument for comparison")
)

type cmpKind int

const (
	cmpInvalidKind cmpKind = iota
	cmpBoolKind
	cmpComplexKind
	cmpIntKind
	cmpFloatKind
	cmpStringKind
	cmpUintKind
)

func bindBoundedComparisonAndIndexBuiltins(funcs template.FuncMap, charge builtinChargeFn) {
	funcs["eq"] = func(arg1 reflect.Value, arg2 ...reflect.Value) (bool, error) {
		return boundedEq("eq", charge, arg1, arg2...)
	}
	funcs["ne"] = func(arg1, arg2 reflect.Value) (bool, error) {
		equal, err := boundedEq("ne", charge, arg1, arg2)
		return !equal, err
	}
	funcs["lt"] = func(arg1, arg2 reflect.Value) (bool, error) {
		return boundedLt("lt", charge, arg1, arg2)
	}
	funcs["le"] = func(arg1, arg2 reflect.Value) (bool, error) {
		less, err := boundedLt("le", charge, arg1, arg2)
		if err != nil || less {
			return less, err
		}
		return boundedEq("le", nil, arg1, arg2)
	}
	funcs["gt"] = func(arg1, arg2 reflect.Value) (bool, error) {
		return boundedLt("gt", charge, arg2, arg1)
	}
	funcs["ge"] = func(arg1, arg2 reflect.Value) (bool, error) {
		greater, err := boundedLt("ge", charge, arg2, arg1)
		if err != nil || greater {
			return greater, err
		}
		return boundedEq("ge", nil, arg1, arg2)
	}
	funcs["index"] = func(item reflect.Value, indexes ...reflect.Value) (reflect.Value, error) {
		return boundedIndex(charge, item, indexes...)
	}
}

func indirectInterfaceValue(v reflect.Value) reflect.Value {
	if v.Kind() != reflect.Interface {
		return v
	}
	if v.IsNil() {
		return reflect.Value{}
	}
	return v.Elem()
}

func indirectValue(v reflect.Value) (rv reflect.Value, isNil bool) {
	for ; v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface; v = v.Elem() {
		if v.IsNil() {
			return v, true
		}
	}
	return v, false
}

func intLikeKind(typ reflect.Kind) bool {
	switch typ {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	default:
		return false
	}
}

func prepareIndexArg(value reflect.Value, argType reflect.Type) (reflect.Value, error) {
	if !value.IsValid() {
		if !canBeNilKind(argType.Kind()) {
			return reflect.Value{}, fmt.Errorf("value is nil; should be of type %s", argType)
		}
		value = reflect.Zero(argType)
	}
	if value.Type().AssignableTo(argType) {
		return value, nil
	}
	if intLikeKind(value.Kind()) && intLikeKind(argType.Kind()) && value.Type().ConvertibleTo(argType) {
		return value.Convert(argType), nil
	}
	return reflect.Value{}, fmt.Errorf("value has type %s; should be %s", value.Type(), argType)
}

func canBeNilKind(k reflect.Kind) bool {
	switch k {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return true
	default:
		return false
	}
}

func parseSliceIndexArg(idx reflect.Value, limit int) (int, error) {
	var x int64
	switch idx.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		x = idx.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		u := idx.Uint()
		if u >= uint64(limit) {
			return 0, fmt.Errorf("index out of range: %d", u)
		}
		return int(u), nil
	case reflect.Invalid:
		return 0, errors.New("cannot index slice/array with nil")
	default:
		return 0, fmt.Errorf("cannot index slice/array with type %s", idx.Type())
	}
	if x < 0 || int(x) < 0 || int(x) >= limit {
		return 0, fmt.Errorf("index out of range: %d", x)
	}
	return int(x), nil
}

func boundedIndex(charge builtinChargeFn, item reflect.Value, indexes ...reflect.Value) (reflect.Value, error) {
	if charge != nil {
		strBytes := 0
		for _, rawIdx := range indexes {
			idx := indirectInterfaceValue(rawIdx)
			if idx.IsValid() && idx.Kind() == reflect.String {
				strBytes += idx.Len()
			}
		}
		if err := charge("index", strBytes, len(indexes)); err != nil {
			return reflect.Value{}, err
		}
	}
	item = indirectInterfaceValue(item)
	if !item.IsValid() {
		return reflect.Value{}, errors.New("index of untyped nil")
	}
	for _, rawIdx := range indexes {
		idx := indirectInterfaceValue(rawIdx)
		var isNil bool
		if item, isNil = indirectValue(item); isNil {
			return reflect.Value{}, errors.New("index of nil pointer")
		}
		switch item.Kind() {
		case reflect.Array, reflect.Slice, reflect.String:
			x, err := parseSliceIndexArg(idx, item.Len())
			if err != nil {
				return reflect.Value{}, err
			}
			item = item.Index(x)
		case reflect.Map:
			key, err := prepareIndexArg(idx, item.Type().Key())
			if err != nil {
				return reflect.Value{}, err
			}
			if x := item.MapIndex(key); x.IsValid() {
				item = x
			} else {
				item = reflect.Zero(item.Type().Elem())
			}
		default:
			return reflect.Value{}, fmt.Errorf("can't index item of type %s", item.Type())
		}
	}
	return item, nil
}

func basicCmpKind(v reflect.Value) (cmpKind, error) {
	switch v.Kind() {
	case reflect.Bool:
		return cmpBoolKind, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return cmpIntKind, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return cmpUintKind, nil
	case reflect.Float32, reflect.Float64:
		return cmpFloatKind, nil
	case reflect.Complex64, reflect.Complex128:
		return cmpComplexKind, nil
	case reflect.String:
		return cmpStringKind, nil
	default:
		return cmpInvalidKind, errBadComparisonType
	}
}

func isNilReflectValue(v reflect.Value) bool {
	if !v.IsValid() {
		return true
	}
	if canBeNilKind(v.Kind()) {
		return v.IsNil()
	}
	return false
}

func canCompareReflectValues(v1, v2 reflect.Value) bool {
	k1 := v1.Kind()
	k2 := v2.Kind()
	return k1 == k2 || k1 == reflect.Invalid || k2 == reflect.Invalid
}

func boundedEq(name string, charge builtinChargeFn, arg1 reflect.Value, arg2 ...reflect.Value) (bool, error) {
	arg1 = indirectInterfaceValue(arg1)
	if len(arg2) == 0 {
		return false, errNoComparison
	}
	if charge != nil {
		if err := charge(name, 0, len(arg2)); err != nil {
			return false, err
		}
	}
	k1, _ := basicCmpKind(arg1)
	for _, arg := range arg2 {
		arg = indirectInterfaceValue(arg)
		k2, _ := basicCmpKind(arg)
		if charge != nil && k1 == cmpStringKind && k2 == cmpStringKind {
			if err := charge(name, min(arg1.Len(), arg.Len())+1, 0); err != nil {
				return false, err
			}
		}
		truth, err := compareEqualPair(arg1, k1, arg, k2)
		if err != nil {
			return false, err
		}
		if truth {
			return true, nil
		}
	}
	return false, nil
}

func compareEqualPair(arg1 reflect.Value, k1 cmpKind, arg reflect.Value, k2 cmpKind) (bool, error) {
	if k1 != k2 {
		switch {
		case k1 == cmpIntKind && k2 == cmpUintKind:
			return arg1.Int() >= 0 && uint64(arg1.Int()) == arg.Uint(), nil
		case k1 == cmpUintKind && k2 == cmpIntKind:
			return arg.Int() >= 0 && arg1.Uint() == uint64(arg.Int()), nil
		default:
			if arg1.IsValid() && arg.IsValid() {
				return false, fmt.Errorf("incompatible types for comparison: %v and %v", arg1.Type(), arg.Type())
			}
			return false, nil
		}
	}
	switch k1 {
	case cmpBoolKind:
		return arg1.Bool() == arg.Bool(), nil
	case cmpComplexKind:
		return arg1.Complex() == arg.Complex(), nil
	case cmpFloatKind:
		return arg1.Float() == arg.Float(), nil
	case cmpIntKind:
		return arg1.Int() == arg.Int(), nil
	case cmpStringKind:
		return arg1.String() == arg.String(), nil
	case cmpUintKind:
		return arg1.Uint() == arg.Uint(), nil
	default:
		if !canCompareReflectValues(arg1, arg) {
			return false, fmt.Errorf("non-comparable types %v and %v", arg1.Type(), arg.Type())
		}
		if isNilReflectValue(arg1) || isNilReflectValue(arg) {
			return isNilReflectValue(arg) == isNilReflectValue(arg1), nil
		}
		if !arg.Type().Comparable() {
			return false, fmt.Errorf("non-comparable type %v", arg.Type())
		}
		return arg1.Interface() == arg.Interface(), nil
	}
}

func boundedLt(name string, charge builtinChargeFn, arg1, arg2 reflect.Value) (bool, error) {
	arg1 = indirectInterfaceValue(arg1)
	k1, err := basicCmpKind(arg1)
	if err != nil {
		return false, err
	}
	arg2 = indirectInterfaceValue(arg2)
	k2, err := basicCmpKind(arg2)
	if err != nil {
		return false, err
	}
	if charge != nil {
		strBytes := 0
		if k1 == cmpStringKind && k2 == cmpStringKind {
			strBytes = min(arg1.Len(), arg2.Len()) + 1
		}
		if err := charge(name, strBytes, 1); err != nil {
			return false, err
		}
	}
	if k1 != k2 {
		switch {
		case k1 == cmpIntKind && k2 == cmpUintKind:
			return arg1.Int() < 0 || uint64(arg1.Int()) < arg2.Uint(), nil
		case k1 == cmpUintKind && k2 == cmpIntKind:
			return arg2.Int() >= 0 && arg1.Uint() < uint64(arg2.Int()), nil
		default:
			return false, fmt.Errorf("incompatible types for comparison: %v and %v", arg1.Type(), arg2.Type())
		}
	}
	switch k1 {
	case cmpBoolKind, cmpComplexKind:
		return false, errBadComparisonType
	case cmpFloatKind:
		return arg1.Float() < arg2.Float(), nil
	case cmpIntKind:
		return arg1.Int() < arg2.Int(), nil
	case cmpStringKind:
		return arg1.String() < arg2.String(), nil
	case cmpUintKind:
		return arg1.Uint() < arg2.Uint(), nil
	default:
		return false, errBadComparisonType
	}
}
