package dispatch

import "net/http"

// Failure is a handler's answer to a request it could not carry out. The
// dispatcher sends Body with status Status, so a reader that looks at the
// status and one that looks only at the body both see the failure: newer
// platform releases read the status, 1.17 and earlier read only the body's
// `success` and `msg`.
//
// A handler returns one instead of returning a failure body with a nil error,
// which the dispatcher sends with status 200 as if the action had worked.
type Failure struct {
	Status  int
	Message string
	Body    map[string]any
}

func (f *Failure) Error() string { return f.Message }

// Fail returns a Failure. message is for the agent's log; the reply is body.
// A status outside 400–599 is sent as 500, and a nil body as
// {"success": false, "error": message}: a failure must never read as success,
// and the task poller writes into the body it gets.
func Fail(status int, message string, body map[string]any) error {
	if status < 400 || status > 599 {
		status = http.StatusInternalServerError
	}
	if body == nil {
		body = map[string]any{"success": false, "error": message}
	}
	return &Failure{Status: status, Message: message, Body: body}
}
