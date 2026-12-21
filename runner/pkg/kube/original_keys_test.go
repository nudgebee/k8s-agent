package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// resourceYAML runs get_resource_yaml and decodes the YAML file from its reply,
// as the UI does.
func resourceYAML(t *testing.T, c *Client, params map[string]any) string {
	t.Helper()
	res, err := Handlers(c, nil, "acc")["get_resource_yaml"](context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Findings []struct {
			Evidence []struct {
				Data string `json:"data"`
			} `json:"evidence"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	var blocks []struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}
	if err := json.Unmarshal([]byte(reply.Findings[0].Evidence[0].Data), &blocks); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if b.Type != "yaml" {
			continue
		}
		data, _ := b.Data.(string)
		text, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(data, "b'"), "'"))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	t.Fatal("no YAML in the reply")
	return ""
}

// The UI's YAML editor sends this back to replace_workload, so it must be the
// object Kubernetes holds: field names like hostIP, which the snake_case copy
// can't be turned back into, and one object, not a list.
func TestGetResourceYAML_OriginalKeysCanBeSentBack(t *testing.T) {
	pod := newPod("web-0", "app")
	pod.Object["spec"] = map[string]any{
		"hostIPC": true,
		"containers": []any{map[string]any{"name": "web", "imagePullPolicy": "Always",
			"ports": []any{map[string]any{"containerPort": int64(80), "hostIP": "10.0.0.1"}}}},
	}
	c := newFakeDynamic(t, pod.DeepCopy(), newPod("db-0", "app"))
	params := map[string]any{"kind": "Pod", "namespace": "app", "name": "web-0", "original_keys": true}

	var got map[string]any
	if err := yaml.Unmarshal([]byte(resourceYAML(t, c, params)), &got); err != nil {
		t.Fatalf("not one object: %v", err)
	}
	want, err := json.Marshal(pod.Object)
	if err != nil {
		t.Fatal(err)
	}
	var wantObj map[string]any
	if err := json.Unmarshal(want, &wantObj); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, wantObj) {
		t.Errorf("got  %v\nwant %v", got, wantObj)
	}
	params["name"] = "gone"
	if _, err := Handlers(c, nil, "acc")["get_resource_yaml"](context.Background(), params); err == nil {
		t.Error("a name that isn't there must be an error, not an empty list")
	}
	if _, err := unmarshalList(resourceYAML(t, c, map[string]any{"kind": "Pod", "namespace": "app", "original_keys": true})); err != nil {
		t.Errorf("without a name it stays a list: %v", err)
	}
}

// Callers that don't ask keep the snake_case list they parse today.
func TestGetResourceYAML_DefaultShapeIsUnchanged(t *testing.T) {
	text := resourceYAML(t, newFakeDynamic(t, newPod("web-0", "app")), map[string]any{"kind": "Pod", "namespace": "app", "name": "web-0"})
	list, err := unmarshalList(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0]["api_version"] != "v1" {
		t.Errorf("got %s", text)
	}
}

func unmarshalList(text string) ([]map[string]any, error) {
	var list []map[string]any
	err := yaml.Unmarshal([]byte(text), &list)
	return list, err
}
