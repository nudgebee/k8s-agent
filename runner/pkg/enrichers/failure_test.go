package enrichers

import (
	"errors"
	"reflect"
	"testing"

	"github.com/nudgebee/nudgebee-agent/pkg/dispatch"
)

// failure returns the *dispatch.Failure a handler returned, and fails the test
// when it returned anything else.
func failure(t *testing.T, resp any, err error) *dispatch.Failure {
	t.Helper()
	var f *dispatch.Failure
	if !errors.As(err, &f) {
		t.Fatalf("got reply %v, error %v; want a *dispatch.Failure", resp, err)
		return nil
	}
	if resp != nil {
		t.Errorf("reply = %v beside a failure; want nil", resp)
	}
	return f
}

// The body of a Fail is the ErrorResponse readers of the body already know
// (platform 1.17 and earlier read only success and msg), plus the message in
// "error", where readers of the status look for it.
func TestFail_SendsTheErrorResponseBodyWithItsCode(t *testing.T) {
	f := failure(t, nil, Fail("nope", 404))
	if f.Status != 404 {
		t.Errorf("status = %d; want 404", f.Status)
	}
	want := map[string]any{"success": false, "msg": "nope", "error_code": 404, "error": "nope"}
	if !reflect.DeepEqual(f.Body, want) {
		t.Errorf("body = %v; want %v", f.Body, want)
	}
}
