package secrets

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeKube(testState *testing.T, status int, ns string) *Kube {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/api/v1/namespaces/"+ns+"/secrets/backup" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"data":{"POSTGRES_PASSWORD":"` + base64.StdEncoding.EncodeToString([]byte("hunter2")) + `"}}`))
	}))
	testState.Cleanup(srv.Close)
	return &Kube{APIURL: srv.URL, HTTP: srv.Client(),
		Token:     func() (string, error) { return "tok", nil },
		DefaultNS: func() (string, error) { return "own-ns", nil }}
}

func TestKubeReadsAndDecodesSecret(testState *testing.T) {
	for path, ns := range map[string]string{"app/backup": "app", "backup": "own-ns"} {
		got, err := fakeKube(testState, http.StatusOK, ns).Read(context.Background(), path)
		if err != nil || got["POSTGRES_PASSWORD"] != "hunter2" {
			testState.Errorf("%s: got %v err=%v", path, got, err)
		}
	}
}

func TestKubeErrorsSayWhatToDo(testState *testing.T) {
	_, err := fakeKube(testState, http.StatusOK, "other").Read(context.Background(), "app/backup")
	if err == nil || !strings.Contains(err.Error(), "needs `get`") {
		testState.Errorf("forbidden: %v", err)
	}
	_, err = fakeKube(testState, http.StatusNotFound, "app").Read(context.Background(), "app/backup")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		testState.Errorf("not found: %v", err)
	}
}

func TestKubeFromPodOutsideCluster(testState *testing.T) {
	testState.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := KubeFromPod(); err == nil || !strings.Contains(err.Error(), "not running in a pod") {
		testState.Errorf("got %v", err)
	}
}

func TestEnvReadsProcessEnvironment(testState *testing.T) {
	testState.Setenv("S3_ACCESS_KEY_ID", "abc")
	got, err := Env{}.Read(context.Background(), "ignored")
	if err != nil || got["S3_ACCESS_KEY_ID"] != "abc" {
		testState.Errorf("got %v err=%v", got["S3_ACCESS_KEY_ID"], err)
	}
}
