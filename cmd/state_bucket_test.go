// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"

	"cloud.google.com/go/storage"
	"github.com/zclconf/go-cty/cty"
)

// fakeGcs is a minimal stand-in for the GCS JSON API. Bucket lookups (GET)
// answer with lookupStatus; anything else is treated as a bucket creation.
type fakeGcs struct {
	mu           sync.Mutex
	lookupStatus int
	lookups      []string
	creates      []string // request URI of each creation
	createBodies []string
}

func (f *fakeGcs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet {
		f.lookups = append(f.lookups, r.URL.Path)
		w.WriteHeader(f.lookupStatus)
		if f.lookupStatus == http.StatusOK {
			_, _ = w.Write([]byte(`{"name":"bucket"}`))
		} else {
			_, _ = w.Write([]byte(`{"error":{"code":0,"message":"` + http.StatusText(f.lookupStatus) + `"}}`))
		}
		return
	}
	f.creates = append(f.creates, r.URL.RequestURI())
	f.createBodies = append(f.createBodies, string(body))
	_, _ = w.Write([]byte(`{"name":"bucket"}`))
}

// clearBackendEnv unsets the Terraform backend environment variables that
// gcluster reads, so that the tests do not depend on the caller's environment.
func clearBackendEnv(t *testing.T) {
	t.Helper()
	for _, name := range append(append([]string{universeDomainEnv, shell.AirGappedEnvVar}, backendCustomEndpointEnv...), backendCredentialEnv...) {
		t.Setenv(name, "")
	}
}

// useFakeGcs points the storage client at a fake GCS server.
func useFakeGcs(t *testing.T, lookupStatus int) *fakeGcs {
	t.Helper()
	clearBackendEnv(t)
	f := &fakeGcs{lookupStatus: lookupStatus}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("STORAGE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
	return f
}

// stubConfirm sets --auto-approve and the answer to any prompt, and returns
// the prompts that were shown.
func stubConfirm(t *testing.T, autoApprove, answer bool) *[]string {
	t.Helper()
	prompts := []string{}
	origAuto, origConfirm := flagAutoApprove, confirmActionFunc
	flagAutoApprove = autoApprove
	confirmActionFunc = func(prompt string) bool {
		prompts = append(prompts, prompt)
		return answer
	}
	t.Cleanup(func() { flagAutoApprove, confirmActionFunc = origAuto, origConfirm })
	return &prompts
}

func backendGroup(name, backendType string, cfg map[string]cty.Value) config.Group {
	return config.Group{
		Name: config.GroupName(name),
		TerraformBackend: config.TerraformBackend{
			Type:          backendType,
			Configuration: config.NewDict(cfg),
		},
	}
}

func stateBucketBlueprint(vars map[string]cty.Value, groups ...config.Group) config.Blueprint {
	if vars == nil {
		vars = map[string]cty.Value{
			"project_id": cty.StringVal("my-project"),
			"region":     cty.StringVal("us-central1"),
		}
	}
	return config.Blueprint{Vars: config.NewDict(vars), Groups: groups}
}

func plainGcsBlueprint() config.Blueprint {
	return stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket": cty.StringVal("my-state"),
	}))
}

func TestStateBucketExists(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusOK)
	prompts := stubConfirm(t, false, false)
	bp := plainGcsBlueprint()

	if err := verifyGcsBuckets(context.Background(), bp); err != nil {
		t.Errorf("create: unexpected error: %v", err)
	}
	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("deploy: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 2 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got lookups=%v creates=%v prompts=%v; want two lookups only", gcs.lookups, gcs.creates, *prompts)
	}
}

func TestStateBucketMissingCreateOnlyWarns(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, true)

	if err := verifyGcsBuckets(context.Background(), plainGcsBlueprint()); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.lookups) != 1 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("create must look up once, and not prompt or create; got lookups=%v creates=%v prompts=%v", gcs.lookups, gcs.creates, *prompts)
	}
}

func TestStateBucketMissingDeployDeclined(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, false)

	err := createGcsBucketsIfMissing(context.Background(), plainGcsBlueprint())
	if err == nil || err.Error() != "user aborted" {
		t.Errorf("got error %v; want \"user aborted\"", err)
	}
	if len(gcs.creates) != 0 {
		t.Errorf("bucket must not be created when declined; got %v", gcs.creates)
	}
	if len(*prompts) != 1 {
		t.Fatalf("got %d prompts; want 1", len(*prompts))
	}
	prompt := (*prompts)[0]
	for _, want := range []string{"'my-state'", "project 'my-project'", "location 'us-central1'",
		"gs://my-state --project=my-project --location=us-central1 --public-access-prevention"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt does not contain %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "local credentials") {
		t.Errorf("prompt for a plain backend must not mention local credentials:\n%s", prompt)
	}
}

func TestStateBucketMissingDeployAccepted(t *testing.T) {
	for _, autoApprove := range []bool{false, true} {
		gcs := useFakeGcs(t, http.StatusNotFound)
		prompts := stubConfirm(t, autoApprove, true)

		if err := createGcsBucketsIfMissing(context.Background(), plainGcsBlueprint()); err != nil {
			t.Errorf("autoApprove=%v: unexpected error: %v", autoApprove, err)
		}
		if wantPrompts := map[bool]int{false: 1, true: 0}[autoApprove]; len(*prompts) != wantPrompts {
			t.Errorf("autoApprove=%v: got %d prompts; want %d", autoApprove, len(*prompts), wantPrompts)
		}
		if len(gcs.creates) != 1 {
			t.Fatalf("autoApprove=%v: got creates=%v; want one", autoApprove, gcs.creates)
		}
		if !strings.Contains(gcs.creates[0], "project=my-project") {
			t.Errorf("bucket created in the wrong project: %s", gcs.creates[0])
		}
		for _, want := range []string{`"name":"my-state"`, `"location":"us-central1"`, `"publicAccessPrevention":"enforced"`} {
			if !strings.Contains(gcs.createBodies[0], want) {
				t.Errorf("creation request does not contain %s: %s", want, gcs.createBodies[0])
			}
		}
	}
}

func TestStateBucketMissingNoRegion(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, true)
	bp := stateBucketBlueprint(map[string]cty.Value{"project_id": cty.StringVal("my-project")},
		backendGroup("primary", "gcs", map[string]cty.Value{"bucket": cty.StringVal("my-state")}))

	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*prompts) != 1 {
		t.Fatalf("got %d prompts; want 1", len(*prompts))
	}
	if !strings.Contains((*prompts)[0], "default location") || strings.Contains((*prompts)[0], "--location") {
		t.Errorf("prompt should mention the default location and no --location flag:\n%s", (*prompts)[0])
	}
	if len(gcs.creates) != 1 {
		t.Errorf("got creates=%v; want one", gcs.creates)
	}
}

func TestStateBucketMissingNoProject(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	// Interactive, so that "no prompt" below is a real check: the missing
	// project_id must be reported before the user is asked anything.
	prompts := stubConfirm(t, false, true)
	bp := stateBucketBlueprint(map[string]cty.Value{"region": cty.StringVal("us-central1")},
		backendGroup("primary", "gcs", map[string]cty.Value{"bucket": cty.StringVal("my-state")}))

	err := createGcsBucketsIfMissing(context.Background(), bp)
	if err == nil {
		t.Fatal("got no error; want a missing project_id error")
	}
	for _, want := range []string{"project_id is missing", `"my-state"`,
		"gcloud storage buckets create gs://my-state --project=<PROJECT_ID> --location=us-central1 --public-access-prevention"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q: %v", want, err)
		}
	}
	if len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got creates=%v prompts=%v; want none", gcs.creates, *prompts)
	}
}

// An inconclusive lookup is not a missing bucket: warn and carry on.
func TestStateBucketLookupInconclusive(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusForbidden)
	prompts := stubConfirm(t, false, true)
	bp := plainGcsBlueprint()

	if err := verifyGcsBuckets(context.Background(), bp); err != nil {
		t.Errorf("create: unexpected error: %v", err)
	}
	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("deploy: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 2 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got lookups=%v creates=%v prompts=%v; want two lookups only", gcs.lookups, gcs.creates, *prompts)
	}
}

// A failed lookup notes that gcluster used local credentials when the backend
// sets its own.
func TestStateBucketLookupFailureNotesLocalCredentials(t *testing.T) {
	useFakeGcs(t, http.StatusForbidden)
	stubConfirm(t, false, true)
	bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket":                      cty.StringVal("my-state"),
		"impersonate_service_account": cty.StringVal("sa@my-project.iam.gserviceaccount.com"),
	}))
	snapshot, _ := logging.CaptureForTesting(t)

	_ = verifyGcsBuckets(context.Background(), bp)
	_ = createGcsBucketsIfMissing(context.Background(), bp)
	_, errOut := snapshot()
	if got := strings.Count(errOut, "The check uses your local credentials"); got != 2 {
		t.Errorf("want the local credentials note in both warnings, got %d:\n%s", got, errOut)
	}
}

func TestStateBucketCustomEndpointSkipped(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, true)
	bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket":                 cty.StringVal("my-state"),
		backendCustomEndpointKey: cty.StringVal("https://storage.example.com/storage/v1/b"),
	}))
	snapshot, _ := logging.CaptureForTesting(t)

	if err := verifyGcsBuckets(context.Background(), bp); err != nil {
		t.Errorf("create: unexpected error: %v", err)
	}
	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("deploy: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 0 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got lookups=%v creates=%v prompts=%v; want no GCS calls and no prompt", gcs.lookups, gcs.creates, *prompts)
	}
	infoOut, _ := snapshot()
	for _, want := range []string{"its backend sets storage_custom_endpoint", "through the default Google Cloud Storage endpoint"} {
		if !strings.Contains(infoOut, want) {
			t.Errorf("log does not contain %q:\n%s", want, infoOut)
		}
	}
}

func TestStateBucketEmptyCustomEndpointIsChecked(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusOK)
	stubConfirm(t, false, false)
	bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket":                 cty.StringVal("my-state"),
		backendCustomEndpointKey: cty.StringVal(""),
	}))

	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.lookups) != 1 {
		t.Errorf("got lookups=%v; want one", gcs.lookups)
	}
}

// A bucket shared by a custom-endpoint backend and a plain one is still checked.
func TestStateBucketSharedWithCustomEndpoint(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusOK)
	stubConfirm(t, false, false)
	bp := stateBucketBlueprint(nil,
		backendGroup("one", "gcs", map[string]cty.Value{
			"bucket":                 cty.StringVal("my-state"),
			backendCustomEndpointKey: cty.StringVal("https://storage.example.com/storage/v1/"),
		}),
		backendGroup("two", "gcs", map[string]cty.Value{"bucket": cty.StringVal("my-state")}))

	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.lookups) != 1 {
		t.Errorf("got lookups=%v; want one", gcs.lookups)
	}
}

func TestStateBucketBackendCredentialsStillCreated(t *testing.T) {
	for _, key := range []string{"credentials", "access_token", "impersonate_service_account"} {
		gcs := useFakeGcs(t, http.StatusNotFound)
		prompts := stubConfirm(t, false, true)
		bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
			"bucket": cty.StringVal("my-state"),
			key:      cty.StringVal("some-value"),
		}))

		if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
			t.Errorf("%s: unexpected error: %v", key, err)
		}
		if len(gcs.creates) != 1 {
			t.Errorf("%s: got creates=%v; want one", key, gcs.creates)
		}
		if len(*prompts) != 1 || !strings.Contains((*prompts)[0], "local credentials") {
			t.Errorf("%s: prompt should say local credentials are used; got %v", key, *prompts)
		}
	}
}

func TestStateBucketNonGcsBackendIgnored(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, true)
	bp := stateBucketBlueprint(nil, backendGroup("primary", "s3", map[string]cty.Value{
		"bucket": cty.StringVal("my-state"),
	}))

	if err := verifyGcsBuckets(context.Background(), bp); err != nil {
		t.Errorf("create: unexpected error: %v", err)
	}
	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("deploy: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 0 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got lookups=%v creates=%v prompts=%v; want none", gcs.lookups, gcs.creates, *prompts)
	}
}

// Not being able to create a client must not stop create or deploy, and is
// tried and reported once, not once per bucket.
func TestStateBucketClientFailureDoesNotBlock(t *testing.T) {
	clearBackendEnv(t)
	prompts := stubConfirm(t, false, true)
	attempts := 0
	orig := newGcsClient
	newGcsClient = func(context.Context) (*storage.Client, error) {
		attempts++
		return nil, errors.New("could not find default credentials")
	}
	t.Cleanup(func() { newGcsClient = orig })
	bp := stateBucketBlueprint(nil,
		backendGroup("one", "gcs", map[string]cty.Value{"bucket": cty.StringVal("state-one")}),
		backendGroup("two", "gcs", map[string]cty.Value{"bucket": cty.StringVal("state-two")}))

	if err := verifyGcsBuckets(context.Background(), bp); err != nil {
		t.Errorf("create: unexpected error: %v", err)
	}
	if attempts != 1 {
		t.Errorf("create: got %d client attempts for two buckets; want 1", attempts)
	}
	attempts = 0
	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("deploy: unexpected error: %v", err)
	}
	if attempts != 1 {
		t.Errorf("deploy: got %d client attempts for two buckets; want 1", attempts)
	}
	if len(*prompts) != 0 {
		t.Errorf("got prompts=%v; want none", *prompts)
	}
}

// Terraform also takes the custom endpoint from the environment.
func TestStateBucketCustomEndpointFromEnv(t *testing.T) {
	for _, name := range []string{"GOOGLE_BACKEND_STORAGE_CUSTOM_ENDPOINT", "GOOGLE_STORAGE_CUSTOM_ENDPOINT"} {
		gcs := useFakeGcs(t, http.StatusNotFound)
		prompts := stubConfirm(t, false, true)
		t.Setenv(name, "https://storage.example.com/storage/v1/b")
		bp := plainGcsBlueprint()
		snapshot, restore := logging.CaptureForTesting(t)

		if err := verifyGcsBuckets(context.Background(), bp); err != nil {
			t.Errorf("%s: create: unexpected error: %v", name, err)
		}
		if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
			t.Errorf("%s: deploy: unexpected error: %v", name, err)
		}
		if len(gcs.lookups) != 0 || len(gcs.creates) != 0 || len(*prompts) != 0 {
			t.Errorf("%s: got lookups=%v creates=%v prompts=%v; want no GCS calls and no prompt", name, gcs.lookups, gcs.creates, *prompts)
		}
		infoOut, _ := snapshot()
		if !strings.Contains(infoOut, "the environment variable "+name) {
			t.Errorf("%s: log does not name the variable:\n%s", name, infoOut)
		}
		restore()
		t.Setenv(name, "")
	}
}

// Terraform also takes backend credentials from the environment. The bucket
// is still created, and the prompt says which credentials are used.
func TestStateBucketCredentialsFromEnv(t *testing.T) {
	for _, name := range []string{"GOOGLE_BACKEND_CREDENTIALS", "GOOGLE_CREDENTIALS", "GOOGLE_OAUTH_ACCESS_TOKEN",
		"GOOGLE_BACKEND_IMPERSONATE_SERVICE_ACCOUNT", "GOOGLE_IMPERSONATE_SERVICE_ACCOUNT"} {
		gcs := useFakeGcs(t, http.StatusNotFound)
		prompts := stubConfirm(t, false, true)
		t.Setenv(name, "some-value")

		if err := createGcsBucketsIfMissing(context.Background(), plainGcsBlueprint()); err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
		if len(gcs.creates) != 1 {
			t.Errorf("%s: got creates=%v; want one", name, gcs.creates)
		}
		if len(*prompts) != 1 || !strings.Contains((*prompts)[0], "local credentials") {
			t.Errorf("%s: prompt should say local credentials are used; got %v", name, *prompts)
		}
		t.Setenv(name, "")
	}
}

// With --auto-approve and backend credentials the bucket is still created, and
// the announcement is a warning that mentions local credentials.
func TestStateBucketAutoApproveWithBackendCredentials(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, true, true)
	bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket":                      cty.StringVal("my-state"),
		"impersonate_service_account": cty.StringVal("sa@my-project.iam.gserviceaccount.com"),
	}))
	snapshot, _ := logging.CaptureForTesting(t)

	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.creates) != 1 || len(*prompts) != 0 {
		t.Errorf("got creates=%v prompts=%v; want one creation and no prompt", gcs.creates, *prompts)
	}
	infoOut, errOut := snapshot()
	if !strings.Contains(errOut, "Auto-approving creation") || !strings.Contains(errOut, "local credentials") {
		t.Errorf("want a warning about auto-approved creation with local credentials, got:\n%s", errOut)
	}
	if strings.Contains(infoOut, "Auto-approving creation") {
		t.Errorf("auto-approved creation should not be logged as info:\n%s", infoOut)
	}
}

// With --auto-approve and a plain backend the announcement is info.
func TestStateBucketAutoApproveLogsInfo(t *testing.T) {
	useFakeGcs(t, http.StatusNotFound)
	stubConfirm(t, true, true)
	snapshot, _ := logging.CaptureForTesting(t)

	if err := createGcsBucketsIfMissing(context.Background(), plainGcsBlueprint()); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	infoOut, errOut := snapshot()
	if !strings.Contains(infoOut, "Auto-approving creation in project 'my-project', location 'us-central1'") {
		t.Errorf("want auto-approved creation logged as info, got:\n%s", infoOut)
	}
	if strings.Contains(errOut, "Auto-approving creation") || strings.Contains(infoOut, "local credentials") {
		t.Errorf("plain backend: no warning and no local credentials note expected:\ninfo:\n%s\nerr:\n%s", infoOut, errOut)
	}
}

// As in Terraform, storage_custom_endpoint in the backend block takes
// precedence over the environment variable, and the log says so.
func TestStateBucketEndpointReasonPrefersBackendSetting(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	stubConfirm(t, false, true)
	t.Setenv("GOOGLE_STORAGE_CUSTOM_ENDPOINT", "https://env.example.com/storage/v1/b")
	bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket":                 cty.StringVal("my-state"),
		backendCustomEndpointKey: cty.StringVal("https://storage.example.com/storage/v1/b"),
	}))
	snapshot, _ := logging.CaptureForTesting(t)

	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	infoOut, _ := snapshot()
	if len(gcs.lookups) != 0 || !strings.Contains(infoOut, "its backend sets storage_custom_endpoint") || strings.Contains(infoOut, "environment variable") {
		t.Errorf("got lookups=%v; want the backend setting named as the reason:\n%s", gcs.lookups, infoOut)
	}
}

func TestBackendSets(t *testing.T) {
	tests := []struct {
		name string
		cfg  map[string]cty.Value
		want bool
	}{
		{"missing", map[string]cty.Value{}, false},
		{"null", map[string]cty.Value{"k": cty.NullVal(cty.String)}, false},
		{"empty string", map[string]cty.Value{"k": cty.StringVal("")}, false},
		{"string", map[string]cty.Value{"k": cty.StringVal("v")}, true},
		{"unknown", map[string]cty.Value{"k": cty.UnknownVal(cty.String)}, true},
		{"number", map[string]cty.Value{"k": cty.NumberIntVal(1)}, true},
		{"marked string", map[string]cty.Value{"k": cty.StringVal("v").Mark("m")}, true},
		{"marked empty string", map[string]cty.Value{"k": cty.StringVal("").Mark("m")}, false},
	}
	for _, tc := range tests {
		if got := backendSets(config.NewDict(tc.cfg), "k"); got != tc.want {
			t.Errorf("%s: got %v; want %v", tc.name, got, tc.want)
		}
	}
}

// An empty credential setting does not count as backend credentials.
func TestStateBucketEmptyCredentialIgnored(t *testing.T) {
	useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, false)
	bp := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{
		"bucket":      cty.StringVal("my-state"),
		"credentials": cty.StringVal(""),
	}))

	_ = createGcsBucketsIfMissing(context.Background(), bp)
	if len(*prompts) != 1 || strings.Contains((*prompts)[0], "local credentials") {
		t.Errorf("want one prompt without the local credentials note, got %v", *prompts)
	}
}

// A custom endpoint given through a blueprint variable is evaluated.
func TestStateBucketEndpointFromVariable(t *testing.T) {
	for _, tc := range []struct {
		endpoint    string
		wantLookups int
	}{{"https://storage.example.com/storage/v1/b", 0}, {"", 1}} {
		gcs := useFakeGcs(t, http.StatusOK)
		stubConfirm(t, false, false)
		bp := stateBucketBlueprint(map[string]cty.Value{
			"project_id": cty.StringVal("my-project"),
			"endpoint":   cty.StringVal(tc.endpoint),
		}, backendGroup("primary", "gcs", map[string]cty.Value{
			"bucket":                 cty.StringVal("my-state"),
			backendCustomEndpointKey: config.GlobalRef("endpoint").AsValue(),
		}))

		if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
			t.Errorf("endpoint=%q: unexpected error: %v", tc.endpoint, err)
		}
		if len(gcs.lookups) != tc.wantLookups {
			t.Errorf("endpoint=%q: got lookups=%v; want %d", tc.endpoint, gcs.lookups, tc.wantLookups)
		}
	}
}

// Only groups whose bucket is checked decide whether local credentials are
// mentioned: a group with a custom endpoint and impersonation does not.
func TestStateBucketSharedBucketCredentialsFromCheckedGroupsOnly(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, false)
	bp := stateBucketBlueprint(nil,
		backendGroup("one", "gcs", map[string]cty.Value{
			"bucket":                      cty.StringVal("my-state"),
			backendCustomEndpointKey:      cty.StringVal("https://storage.example.com/storage/v1/b"),
			"impersonate_service_account": cty.StringVal("sa@my-project.iam.gserviceaccount.com"),
		}),
		backendGroup("two", "gcs", map[string]cty.Value{"bucket": cty.StringVal("my-state")}))

	_ = createGcsBucketsIfMissing(context.Background(), bp)
	if len(gcs.lookups) != 1 || len(*prompts) != 1 || strings.Contains((*prompts)[0], "local credentials") {
		t.Errorf("got lookups=%v prompts=%v; want one lookup and a prompt without the local credentials note", gcs.lookups, *prompts)
	}
}

// Packer groups inherit terraform_backend_defaults but do not use a Terraform
// backend: they neither defeat the custom endpoint skip nor add a bucket.
func TestStateBucketPackerGroupIgnored(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, true)
	tf := backendGroup("tf", "gcs", map[string]cty.Value{
		"bucket":                 cty.StringVal("shared"),
		backendCustomEndpointKey: cty.StringVal("https://storage.example.com/storage/v1/b"),
	})
	tf.Modules = []config.Module{{ID: "net", Kind: config.TerraformKind}}
	image := backendGroup("image", "gcs", map[string]cty.Value{"bucket": cty.StringVal("shared")})
	image.Modules = []config.Module{{ID: "img", Kind: config.PackerKind}}
	imageOnly := backendGroup("image2", "gcs", map[string]cty.Value{"bucket": cty.StringVal("packer-only")})
	imageOnly.Modules = []config.Module{{ID: "img2", Kind: config.PackerKind}}
	bp := stateBucketBlueprint(nil, tf, image, imageOnly)

	if err := verifyGcsBuckets(context.Background(), bp); err != nil {
		t.Errorf("create: unexpected error: %v", err)
	}
	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("deploy: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 0 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got lookups=%v creates=%v prompts=%v; want no GCS calls", gcs.lookups, gcs.creates, *prompts)
	}
}

// Before `gcluster deploy <blueprint>` continues to deploy, create only
// validates the bucket names; it does not look them up.
func TestCheckStateBucketsOnCreate(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	stubConfirm(t, false, false)

	if err := checkStateBucketsOnCreate(context.Background(), plainGcsBlueprint(), true); err != nil {
		t.Errorf("deploy follows: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 0 {
		t.Errorf("deploy follows: got lookups=%v; want none", gcs.lookups)
	}
	empty := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{"bucket": cty.StringVal("")}))
	if err := checkStateBucketsOnCreate(context.Background(), empty, true); err == nil {
		t.Error("deploy follows: want an error for an empty bucket name")
	}
	if err := checkStateBucketsOnCreate(context.Background(), plainGcsBlueprint(), false); err != nil {
		t.Errorf("create only: unexpected error: %v", err)
	}
	if len(gcs.lookups) != 1 {
		t.Errorf("create only: got lookups=%v; want one", gcs.lookups)
	}
}

// deploy --only checks only the buckets of the selected groups.
func TestStateBucketOnlySelectedGroups(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusOK)
	stubConfirm(t, false, false)
	origOnly, origSkip := flagOnlyGroups, flagSkipGroups
	flagOnlyGroups, flagSkipGroups = []string{"two"}, nil
	t.Cleanup(func() { flagOnlyGroups, flagSkipGroups = origOnly, origSkip })
	bp := stateBucketBlueprint(nil,
		backendGroup("one", "gcs", map[string]cty.Value{"bucket": cty.StringVal("state-one")}),
		backendGroup("two", "gcs", map[string]cty.Value{"bucket": cty.StringVal("state-two")}))

	selected := withSelectedGroups(bp)
	if len(selected.Groups) != 1 || selected.Groups[0].Name != "two" || len(bp.Groups) != 2 {
		t.Fatalf("got selected=%v original=%d; want only group two, original unchanged", selected.Groups, len(bp.Groups))
	}
	if err := createGcsBucketsIfMissing(context.Background(), selected); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.lookups) != 1 || !strings.HasSuffix(gcs.lookups[0], "/state-two") {
		t.Errorf("got lookups=%v; want only state-two", gcs.lookups)
	}
}

// providerGroup is a plain "gcs" backend group whose Google provider
// configuration is cfg.
func providerGroup(name, provider string, cfg map[string]cty.Value) config.Group {
	g := backendGroup(name, "gcs", map[string]cty.Value{"bucket": cty.StringVal("my-state")})
	g.TerraformProviders = map[string]config.TerraformProvider{
		provider: {Source: "hashicorp/" + provider, Configuration: config.NewDict(cfg)},
	}
	return g
}

// A Google provider that deploys to another universe is only checked when the
// storage client also uses that universe, through GOOGLE_CLOUD_UNIVERSE_DOMAIN.
func TestStateBucketOtherUniverse(t *testing.T) {
	ref := config.GlobalRef("universe_domain").AsValue()
	tests := []struct {
		name        string
		provider    string
		domain      cty.Value
		varDomain   string
		env         string
		wantLookups int
		wantLog     string
	}{
		{"no universe_domain", "google", cty.NilVal, "", "", 1, ""},
		{"default universe", "google", cty.StringVal("googleapis.com"), "", "", 1, ""},
		{"empty universe", "google", cty.StringVal(""), "", "", 1, ""},
		{"null universe", "google", cty.NullVal(cty.String), "", "", 1, ""},
		{"other universe, env unset", "google", cty.StringVal("apis-x.goog"), "", "", 0,
			`the "google" provider of group "primary" sets universe_domain to 'apis-x.goog', while GOOGLE_CLOUD_UNIVERSE_DOMAIN is not set`},
		{"other universe, env differs", "google", cty.StringVal("apis-x.goog"), "", "apis-y.goog", 0,
			"GOOGLE_CLOUD_UNIVERSE_DOMAIN is set to 'apis-y.goog'"},
		{"other universe, env matches", "google", cty.StringVal("apis-x.goog"), "", "apis-x.goog", 1, ""},
		{"google-beta provider", "google-beta", cty.StringVal("apis-x.goog"), "", "", 0, `the "google-beta" provider`},
		{"other universe from variable", "google", ref, "apis-x.goog", "", 0, "universe_domain to 'apis-x.goog'"},
		{"default universe from variable", "google", ref, "googleapis.com", "", 1, ""},
		{"unknown universe", "google", cty.UnknownVal(cty.String), "", "", 0, "universe_domain to a value that is not known yet"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gcs := useFakeGcs(t, http.StatusOK)
			prompts := stubConfirm(t, false, false)
			t.Setenv(universeDomainEnv, tc.env)
			cfg := map[string]cty.Value{"project": cty.StringVal("my-project")}
			if tc.domain != cty.NilVal {
				cfg[providerUniverseDomainKey] = tc.domain
			}
			bp := stateBucketBlueprint(map[string]cty.Value{
				"project_id":      cty.StringVal("my-project"),
				"universe_domain": cty.StringVal(tc.varDomain),
			}, providerGroup("primary", tc.provider, cfg))
			snapshot, _ := logging.CaptureForTesting(t)

			if err := verifyGcsBuckets(context.Background(), bp); err != nil {
				t.Errorf("create: unexpected error: %v", err)
			}
			if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
				t.Errorf("deploy: unexpected error: %v", err)
			}
			if len(gcs.lookups) != 2*tc.wantLookups || len(gcs.creates) != 0 || len(*prompts) != 0 {
				t.Errorf("got lookups=%v creates=%v prompts=%v; want %d lookup(s) per command", gcs.lookups, gcs.creates, *prompts, tc.wantLookups)
			}
			infoOut, _ := snapshot()
			if tc.wantLog != "" && !strings.Contains(infoOut, tc.wantLog) {
				t.Errorf("log does not contain %q:\n%s", tc.wantLog, infoOut)
			}
			if tc.wantLog == "" && strings.Contains(infoOut, "Not checking") {
				t.Errorf("bucket unexpectedly not checked:\n%s", infoOut)
			}
		})
	}
}

// A bucket shared with a group in the default universe is still checked.
func TestStateBucketOtherUniverseSharedBucket(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusOK)
	stubConfirm(t, false, false)
	other := providerGroup("one", "google", map[string]cty.Value{providerUniverseDomainKey: cty.StringVal("apis-x.goog")})
	bp := stateBucketBlueprint(nil, other, providerGroup("two", "google", map[string]cty.Value{}))

	if err := createGcsBucketsIfMissing(context.Background(), bp); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.lookups) != 1 {
		t.Errorf("got lookups=%v; want one", gcs.lookups)
	}
}

// In air-gapped mode create only validates the bucket names, and says that the
// buckets are not checked.
func TestCheckStateBucketsOnCreateAirGapped(t *testing.T) {
	gcs := useFakeGcs(t, http.StatusNotFound)
	prompts := stubConfirm(t, false, true)
	t.Setenv(shell.AirGappedEnvVar, "true")
	snapshot, _ := logging.CaptureForTesting(t)

	if err := checkStateBucketsOnCreate(context.Background(), plainGcsBlueprint(), false); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if len(gcs.lookups) != 0 || len(gcs.creates) != 0 || len(*prompts) != 0 {
		t.Errorf("got lookups=%v creates=%v prompts=%v; want no GCS calls", gcs.lookups, gcs.creates, *prompts)
	}
	if infoOut, _ := snapshot(); !strings.Contains(infoOut, "GCLUSTER_AIR_GAPPED is set") {
		t.Errorf("log does not name GCLUSTER_AIR_GAPPED:\n%s", infoOut)
	}
	empty := stateBucketBlueprint(nil, backendGroup("primary", "gcs", map[string]cty.Value{"bucket": cty.StringVal("")}))
	if err := checkStateBucketsOnCreate(context.Background(), empty, false); err == nil {
		t.Error("want an error for an empty bucket name")
	}
}

func TestStateBucketsAirGapped(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{{"", false}, {"false", false}, {"true", true}, {"1", true}} {
		t.Setenv(shell.AirGappedEnvVar, tc.value)
		if got := stateBucketsAirGapped(); got != tc.want {
			t.Errorf("%s=%q: got %v; want %v", shell.AirGappedEnvVar, tc.value, got, tc.want)
		}
	}
}
