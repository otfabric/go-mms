// SPDX-License-Identifier: MIT

// Package panicval renders the value of a recovered panic for a log line
// or an error without calling methods of the application's types.
//
// A panic value raised by application code may be of an application type
// whose String, Error, Format or LogValue method is itself application
// code: it may block, panic again or call back into the library. The
// library logs and reports the value where the application cannot be
// waited for, so it renders only what it can render without such a call.
package panicval

import (
	"fmt"
	"reflect"
	"strings"
)

// String returns a rendering of v that calls no method of an application
// type:
//   - a string, a bool or a number is rendered as its value;
//   - an error of the Go runtime, or one made by errors.New or fmt.Errorf,
//     is rendered by its Error method, which only returns the stored text;
//   - an error made by errors.Join is rendered as the renderings of the
//     errors it joins, one per line: its own Error method would call
//     theirs, which may be application code;
//   - any other value is rendered as its type, for example
//     "panic value of type *app.Fault".
func String(v any) string {
	return render(v, maxJoinDepth)
}

// maxJoinDepth bounds how deep joined errors are rendered.
const maxJoinDepth = 8

func render(v any, depth int) string {
	switch x := v.(type) {
	case nil:
		return "nil"
	case string:
		return x
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, complex64, complex128:
		return fmt.Sprint(x)
	case error:
		switch trusted(reflect.TypeOf(x)) {
		case storedText:
			return x.Error()
		case joined:
			if depth > 0 {
				// The Unwrap method of errors.Join's type returns the
				// stored slice; the errors in it are rendered here.
				errs := x.(interface{ Unwrap() []error }).Unwrap()
				parts := make([]string, len(errs))
				for i, e := range errs {
					parts[i] = render(e, depth-1)
				}
				return strings.Join(parts, "\n")
			}
		case untrusted:
		}
	}
	return fmt.Sprintf("panic value of type %T", v)
}

type trust int

const (
	untrusted  trust = iota
	storedText       // Error returns stored text only
	joined           // errors.Join: Error calls the joined errors' Error
)

// trusted reports how far an error of type t may be called: t, or the type
// it points to, must be one of the standard library's error types listed
// here. Any other type, including other types of the same packages, is
// untrusted: its Error may call a method of a wrapped application error.
func trusted(t reflect.Type) trust {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.PkgPath() {
	case "runtime":
		// Runtime errors (runtime.Error, the runtime's own error strings)
		// format values the runtime stored.
		return storedText
	case "errors":
		switch t.Name() {
		case "errorString":
			return storedText
		case "joinError":
			return joined
		}
	case "fmt":
		switch t.Name() {
		case "wrapError", "wrapErrors":
			// fmt.Errorf formatted the message, the wrapped errors'
			// included, when the error was made.
			return storedText
		}
	}
	return untrusted
}
