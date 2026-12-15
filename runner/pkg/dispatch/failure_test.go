package dispatch

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func failingBody() map[string]any {
	return map[string]any{"success": false, "msg": "name and namespace required", "error_code": 400}
}

// A Failure goes out with its own status and its body unchanged: readers that
// look only at the body (platform 1.17 and earlier) see what they
// saw when the same body came with status 200.
func TestDispatch_FailureIsSentWithItsStatusAndBody(t *testing.T) {
	d := New(Config{}, nil, map[string]Handler{
		"logs": SimpleHandler(func(map[string]any) (any, error) {
			return nil, Fail(400, "name and namespace required", failingBody())
		}),
	})
	cap := &captureSend{}
	d.Handle(context.Background(), envelope(t, "logs", "req-f1", nil), cap.send)

	r := cap.only(t)
	if r.StatusCode != 400 {
		t.Errorf("status = %d; want 400", r.StatusCode)
	}
	if !reflect.DeepEqual(r.Data, failingBody()) {
		t.Errorf("data = %v; want %v", r.Data, failingBody())
	}
}

// A handler's Failure wins over the dispatcher's own timeout reply: the
// handler knows what ran out of time.
func TestDispatch_FailureAfterTheDeadlineKeepsItsStatus(t *testing.T) {
	d := New(Config{TaskTimeout: 20 * time.Millisecond}, nil, map[string]Handler{
		"loki": Handler(func(ctx context.Context, _ map[string]any) (any, error) {
			<-ctx.Done()
			return nil, Fail(504, ctx.Err().Error(), map[string]any{"success": false, "data": map[string]any{"error": ctx.Err().Error()}})
		}),
	})
	cap := &captureSend{}
	d.Handle(context.Background(), envelope(t, "loki", "req-f2", nil), cap.send)

	r := cap.only(t)
	if r.StatusCode != 504 {
		t.Errorf("status = %d; want 504", r.StatusCode)
	}
	if data, _ := r.Data.(map[string]any); data["success"] != false {
		t.Errorf("data = %v; want the handler's body", r.Data)
	}
}

// The task poller sends no status, so it gets the body as data, exactly as it
// did before handlers returned Failures.
func TestHandleTrusted_FailureReturnsItsBody(t *testing.T) {
	d := New(Config{}, nil, map[string]Handler{
		"logs": SimpleHandler(func(map[string]any) (any, error) {
			return nil, Fail(400, "name and namespace required", failingBody())
		}),
	})
	data, ok, err := d.HandleTrusted(context.Background(), "logs", nil, false)
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v; want ok with no error", ok, err)
	}
	if !reflect.DeepEqual(data, failingBody()) {
		t.Errorf("data = %v; want %v", data, failingBody())
	}
}

// A failure never reads as a success, even one built without Fail: a status
// below 400 is sent as 500, and a nil body becomes one that says it failed
// (the task poller writes into it).
func TestDispatch_FailureGuardsStatusAndBody(t *testing.T) {
	d := New(Config{}, nil, map[string]Handler{
		"bare": SimpleHandler(func(map[string]any) (any, error) {
			return nil, &Failure{Status: 200, Message: "broken"}
		}),
	})
	want := map[string]any{"success": false, "error": "broken"}

	cap := &captureSend{}
	d.Handle(context.Background(), envelope(t, "bare", "req-f4", nil), cap.send)
	r := cap.only(t)
	if r.StatusCode != 500 {
		t.Errorf("status = %d; want 500", r.StatusCode)
	}
	if !reflect.DeepEqual(r.Data, want) {
		t.Errorf("data = %v; want %v", r.Data, want)
	}

	data, ok, err := d.HandleTrusted(context.Background(), "bare", nil, false)
	if !ok || err != nil || !reflect.DeepEqual(data, want) {
		t.Errorf("trusted: data=%v ok=%v err=%v; want %v", data, ok, err, want)
	}
}

// A failure sent as 504 counts as a timeout in actions_total, like the
// dispatcher's own deadline; any other failure counts as an error.
func TestFailureOutcome(t *testing.T) {
	for status, want := range map[int]string{504: "timeout", 502: "error", 400: "error", 500: "error"} {
		if got := failureOutcome(status); got != want {
			t.Errorf("failureOutcome(%d) = %q; want %q", status, got, want)
		}
	}
}
