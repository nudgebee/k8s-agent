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
func Fail(status int, message string, body map[string]any) error {
	return &Failure{Status: status, Message: message, Body: body}
}

// failureOutcome is the actions_total outcome for a failure sent with status:
// a 504 is a timeout, as when the dispatcher's own deadline fires.
func failureOutcome(status int) string {
	if status == http.StatusGatewayTimeout {
		return "timeout"
	}
	return "error"
}

// reply is the status and body the dispatcher sends for f. A failure must
// never read as a success, and the task poller writes into the body it gets:
// a status outside 400–599 is sent as 500, and a nil body as
// {"success": false, "error": <message>}.
func (f *Failure) reply() (int, map[string]any) {
	status, body := f.Status, f.Body
	if status < 400 || status > 599 {
		status = http.StatusInternalServerError
	}
	if body == nil {
		body = map[string]any{"success": false, "error": f.Message}
	}
	return status, body
}
