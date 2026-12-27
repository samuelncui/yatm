// Package usertext owns how an error reads to the person who uses YATM. The error itself stays a Go
// error whose chain says where it happened; the text beside it says what to do.
package usertext

import (
	"errors"
	"fmt"
	"strings"
)

// texter is an error that carries a text for the user; an empty one means it has none.
type texter interface {
	error
	UserText() string
}

type textError struct {
	error
	text string
}

func (e *textError) UserText() string { return e.text }
func (e *textError) Unwrap() error    { return e.error }

// With adds the text a person reads to err, which keeps its own message and identity. The text is whole
// sentences under the error message rules in docs/architecture/contracts.md; args fill it like fmt.Sprintf
// and carry only what the reader needs and cannot see.
func With(err error, text string, args ...any) error {
	if len(args) > 0 {
		text = fmt.Sprintf(text, args...)
	}
	return &textError{error: err, text: text}
}

const details = "\nDetails: "

// Describe returns err as a person reads it: its outermost text, then the chain that led to it. An error
// without a text is its chain alone.
func Describe(err error) string {
	text := find(err)
	if text == "" {
		return err.Error()
	}
	return text + details + err.Error()
}

// Received is the error behind a message that Describe wrote in another program, with its text if it has one.
func Received(message string) error {
	text, chain, found := strings.Cut(message, details)
	if !found {
		return errors.New(message)
	}
	return &textError{error: errors.New(chain), text: text}
}

// find walks err like errors.Is does and returns the first text that is not empty.
func find(err error) string {
	if own, ok := err.(texter); ok && own.UserText() != "" {
		return own.UserText()
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		if next := wrapped.Unwrap(); next != nil {
			return find(next)
		}
	case interface{ Unwrap() []error }:
		for _, next := range wrapped.Unwrap() {
			if text := find(next); text != "" {
				return text
			}
		}
	}
	return ""
}
