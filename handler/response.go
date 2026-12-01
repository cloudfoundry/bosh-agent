package handler

import (
	bosherr "github.com/cloudfoundry/bosh-utils/errors"
)

type Response interface {
	// Shorten attempts to return a response
	// that can be serialized in a smaller size.
	Shorten() Response
}

type valueResponse struct {
	Value interface{} `json:"value"`
}

func NewValueResponse(value interface{}) Response {
	return valueResponse{Value: value}
}

func (r valueResponse) Shorten() Response {
	return r
}

// FittableValue is a response value that can cut itself when its reply passes the size limit.
type FittableValue interface {
	// FitWithin returns a copy whose json.Marshal output is at most maxJSONBytes long.
	FitWithin(maxJSONBytes int) interface{}
}

type exceptionResponse struct {
	Exception struct {
		Message string `json:"message,omitempty"`
	} `json:"exception"`

	err error
}

func NewExceptionResponse(err error) (resp Response) {
	r := exceptionResponse{}
	r.Exception.Message = err.Error()
	r.err = err
	return r
}

func (r exceptionResponse) Shorten() Response {
	if typedErr, ok := r.err.(bosherr.ShortenableError); ok {
		sr := exceptionResponse{}
		sr.Exception.Message = typedErr.ShortError()
		sr.err = typedErr
		return sr
	}

	return r
}
