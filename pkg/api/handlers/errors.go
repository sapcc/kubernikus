package handlers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-openapi/runtime"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sapcc/kubernikus/pkg/api/models"
)

type ErrorResponse interface {
	SetStatusCode(code int)
	SetPayload(payload *models.Error)
	WriteResponse(rw http.ResponseWriter, producer runtime.Producer)
}

func NewErrorResponse(resp ErrorResponse, code int, msg string, a ...interface{}) ErrorResponse {
	resp.SetStatusCode(code)
	m := fmt.Sprintf(msg, a...)
	c := int64(code)

	resp.SetPayload(&models.Error{
		Message: m,
		Code:    c,
	})
	return resp
}

// errorResponseFor answers with the status code of a Kubernetes API error, and with 500 for any other error.
func errorResponseFor(resp ErrorResponse, err error) ErrorResponse {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return NewErrorResponse(resp, int(status.Status().Code), "%s", err)
	}
	return NewErrorResponse(resp, 500, "%s", err)
}

// newConflict returns an error with status code 409 and the given message.
func newConflict(format string, a ...interface{}) error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusConflict,
		Reason:  metav1.StatusReasonConflict,
		Message: fmt.Sprintf(format, a...),
	}}
}
