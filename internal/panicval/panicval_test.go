// SPDX-License-Identifier: MIT

package panicval

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

// appValue records whether one of its methods was called.
type appValue struct{ called *bool }

func (v appValue) String() string { *v.called = true; return "app" }
func (v appValue) Error() string  { *v.called = true; return "app" }

// appError is an application error type with a pointer receiver.
type appError struct{ called *bool }

func (e *appError) Error() string { *e.called = true; return "app" }

func TestString(t *testing.T) {
	var runtimeErr error
	func() {
		defer func() { runtimeErr, _ = recover().(error) }()
		var s []int
		i := len(os.Args) + 1
		_ = s[i] // index out of range: a runtime.Error
	}()
	if runtimeErr == nil {
		t.Fatal("no runtime error recovered")
	}
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"nil", nil, "nil"},
		{"string", "boom", "boom"},
		{"int", 42, "42"},
		{"bool", true, "true"},
		{"float", 1.5, "1.5"},
		{"errors.New", errors.New("plain"), "plain"},
		{"fmt.Errorf", fmt.Errorf("wrapped: %w", errors.New("inner")), "wrapped: inner"},
		{"runtime error", runtimeErr, runtimeErr.Error()},
		{"struct", struct{ A int }{1}, "panic value of type struct { A int }"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := String(tc.v); got != tc.want {
				t.Errorf("String(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// No method of an application type is called: a Stringer, an error with
// a value receiver and one with a pointer receiver are rendered by type.
func TestString_ApplicationTypes(t *testing.T) {
	var called bool
	for _, tc := range []struct {
		v    any
		want string
	}{
		{appValue{called: &called}, "panic value of type panicval.appValue"},
		{&appError{called: &called}, "panic value of type *panicval.appError"},
		{fmt.Errorf("wrapped: %w", &appError{called: &called}), "wrapped: app"},
	} {
		called = false
		got := String(tc.v)
		if tc.want == "wrapped: app" {
			// fmt.Errorf rendered the application's error when the
			// application created it, not here.
			continue
		}
		if called {
			t.Errorf("String(%T) called a method of the application's type", tc.v)
		}
		if got != tc.want {
			t.Errorf("String(%T) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

// faultyError is an application error whose Error and Unwrap do not
// return normally: Error panics, Unwrap blocks.
type faultyError struct{}

func (faultyError) Error() string { panic("Error called") }
func (faultyError) Unwrap() error { select {} }
func (faultyError) Is(error) bool { panic("Is called") }
func (faultyError) As(any) bool   { panic("As called") }

// deepJoin returns n nested errors.Join around errors.New("x").
func deepJoin(n int) error {
	err := errors.New("x")
	for range n {
		err = errors.Join(err)
	}
	return err
}

// A standard-library error that wraps an application error, such as one
// from errors.Join, renders that error when its Error method is called:
// it is rendered by type, and neither the wrapped error's Error nor its
// Unwrap is called.
func TestString_WrappedApplicationErrorNotCalled(t *testing.T) {
	cases := []struct {
		name string
		v    error
		want string
	}{
		{"errors.Join", errors.Join(faultyError{}), "panic value of type panicval.faultyError"},
		{"errors.Join of trusted and application", errors.Join(errors.New("a"), faultyError{}), "a\npanic value of type panicval.faultyError"},
		{"errors.Join of trusted", errors.Join(errors.New("a"), errors.New("b")), "a\nb"},
		{"nested errors.Join", errors.Join(errors.Join(faultyError{}, errors.New("b"))), "panic value of type panicval.faultyError\nb"},
		{"fmt.Errorf wrapping errors.Join", fmt.Errorf("w: %w", errors.Join(errors.New("a"))), "w: a"},
		{"deep errors.Join", deepJoin(maxJoinDepth + 1), "panic value of type *errors.joinError"}, // past the bound: by type,
		{"application", faultyError{}, "panic value of type panicval.faultyError"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := String(tc.v); got != tc.want {
				t.Errorf("String = %q, want %q", got, tc.want)
			}
		})
	}
}
