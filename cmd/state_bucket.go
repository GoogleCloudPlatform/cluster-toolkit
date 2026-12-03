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
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulewriter"
	"os"

	"cloud.google.com/go/storage"
	"github.com/zclconf/go-cty/cty"
)

// backendCustomEndpointKey is the "gcs" backend setting that points Terraform
// at a storage endpoint other than the default Google Cloud Storage endpoint,
// for example a Private Service Connect endpoint.
const backendCustomEndpointKey = "storage_custom_endpoint"

// backendCredentialKeys are the "gcs" backend settings that make Terraform
// authenticate differently from the local Application Default Credentials.
var backendCredentialKeys = []string{"credentials", "access_token", "impersonate_service_account"}

// Terraform's "gcs" backend also reads the settings above from these
// environment variables when the backend block does not set them. The storage
// client that gcluster uses reads none of them.
var (
	backendCustomEndpointEnv = []string{"GOOGLE_BACKEND_STORAGE_CUSTOM_ENDPOINT", "GOOGLE_STORAGE_CUSTOM_ENDPOINT"}
	backendCredentialEnv     = []string{
		"GOOGLE_BACKEND_CREDENTIALS", "GOOGLE_CREDENTIALS",
		"GOOGLE_OAUTH_ACCESS_TOKEN",
		"GOOGLE_BACKEND_IMPERSONATE_SERVICE_ACCOUNT", "GOOGLE_IMPERSONATE_SERVICE_ACCOUNT",
	}
)

// firstSetEnv returns the first of names that is set to a non-empty value, or "".
func firstSetEnv(names []string) string {
	for _, name := range names {
		if os.Getenv(name) != "" {
			return name
		}
	}
	return ""
}

// newGcsClient creates the client used to look up and create state buckets.
// It is a variable so that tests can replace it.
var newGcsClient = func(ctx context.Context) (*storage.Client, error) {
	return storage.NewClient(ctx)
}

// stateBucket is a GCS bucket holding Terraform state that gcluster can look
// up and, if it is missing, create.
type stateBucket struct {
	name string
	// ownCredentials is true if a backend using this bucket sets its own
	// credentials or impersonation. gcluster still uses local credentials.
	ownCredentials bool
}

// backendSets reports whether an evaluated backend configuration sets key to
// a non-empty value.
func backendSets(cfg config.Dict, key string) bool {
	if !cfg.Has(key) {
		return false
	}
	v, _ := cfg.Get(key).Unmark()
	if v.IsNull() {
		return false
	}
	if v.IsKnown() && v.Type() == cty.String && v.AsString() == "" {
		return false
	}
	return true
}

// bucketUse says how the "gcs" backend of one or more deployment groups uses a
// state bucket.
type bucketUse struct {
	// inGcs is true if Terraform reaches the bucket through the default Google
	// Cloud Storage endpoint, which is the only one gcluster can check.
	inGcs bool
	// ownCredentials is true if Terraform authenticates differently from the
	// local credentials that gcluster uses.
	ownCredentials bool
	// envEndpoint is true if a custom endpoint comes from the environment
	// rather than from the backend block.
	envEndpoint bool
}

// add merges how another group uses the same bucket: the bucket is checked if
// any group reaches it through the default endpoint.
func (u *bucketUse) add(o bucketUse) {
	u.inGcs = u.inGcs || o.inGcs
	u.ownCredentials = u.ownCredentials || o.ownCredentials
	u.envEndpoint = u.envEndpoint || o.envEndpoint
}

// backendTarget reports how Terraform will use the bucket of a "gcs" backend.
// As in Terraform, storage_custom_endpoint in the backend block takes
// precedence over the environment variables.
func backendTarget(cfg config.Dict) bucketUse {
	if backendSets(cfg, backendCustomEndpointKey) {
		return bucketUse{}
	}
	if firstSetEnv(backendCustomEndpointEnv) != "" {
		return bucketUse{envEndpoint: true}
	}
	use := bucketUse{inGcs: true, ownCredentials: firstSetEnv(backendCredentialEnv) != ""}
	for _, key := range backendCredentialKeys {
		if backendSets(cfg, key) {
			use.ownCredentials = true
		}
	}
	return use
}

// customEndpointReason says why a bucket is not looked up.
func customEndpointReason(fromEnv bool) string {
	if name := firstSetEnv(backendCustomEndpointEnv); fromEnv && name != "" {
		return "the environment variable " + name + " sets a custom storage endpoint"
	}
	return "its backend sets " + backendCustomEndpointKey
}

// groupBucketUse returns the state bucket of a group's "gcs" backend and how
// the group uses it; ok is false if the group has no such backend. Packer
// groups are skipped: they inherit terraform_backend_defaults but do not use a
// Terraform backend.
func groupBucketUse(bp config.Blueprint, g config.Group) (name string, use bucketUse, ok bool, err error) {
	be := g.TerraformBackend
	if g.Kind() == config.PackerKind || be.Type != "gcs" || !be.Configuration.Has("bucket") {
		return "", bucketUse{}, false, nil
	}
	cfg, err := bp.EvalDict(be.Configuration)
	if err != nil {
		return "", bucketUse{}, false, fmt.Errorf("failed to evaluate terraform backend configuration for group %q: %w", g.Name, err)
	}
	bucket, _ := cfg.Get("bucket").Unmark()
	if bucket.IsNull() || !bucket.IsKnown() || bucket.Type() != cty.String {
		return "", bucketUse{}, false, nil // reported by GetUniqueGcsBuckets
	}
	return bucket.AsString(), backendTarget(cfg), true, nil
}

// gcsStateBuckets returns the Terraform state buckets that gcluster should
// look up. A bucket is left out, with a log line, if every "gcs" backend that
// uses it has a custom storage endpoint: Terraform does not reach such a bucket
// through the default Google Cloud Storage endpoint, so a lookup there says
// nothing about it.
func gcsStateBuckets(bp config.Blueprint) ([]stateBucket, error) {
	// Also validates the bucket names of all "gcs" backends.
	names, err := modulewriter.GetUniqueGcsBuckets(bp)
	if err != nil {
		return nil, err
	}

	uses := map[string]*bucketUse{}
	for _, g := range bp.Groups {
		name, use, ok, err := groupBucketUse(bp, g)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if uses[name] == nil {
			uses[name] = &bucketUse{}
		}
		uses[name].add(use)
	}

	buckets := []stateBucket{}
	for _, name := range names {
		u, found := uses[name]
		if found && !u.inGcs {
			logging.Info("Not checking Terraform state bucket '%s': %s, so it is not looked up or created through the default Google Cloud Storage endpoint.", name, customEndpointReason(u.envEndpoint))
			continue
		}
		buckets = append(buckets, stateBucket{name: name, ownCredentials: found && u.ownCredentials})
	}
	return buckets, nil
}

// localCredentialsNote explains a failed bucket lookup when Terraform will
// authenticate differently from gcluster.
func localCredentialsNote(bucket stateBucket) string {
	if !bucket.ownCredentials {
		return ""
	}
	return " The check uses your local credentials, while the Terraform backend sets its own credentials or impersonation, so Terraform may still be able to use the bucket."
}

// describeBucketCreation returns where and how a missing state bucket would be
// created, for the confirmation prompt, and the equivalent gcloud command.
func describeBucketCreation(bucket stateBucket, projectID, region string) (target, manualCmd string) {
	target = fmt.Sprintf("project '%s'", projectID)
	manualCmd = fmt.Sprintf("gcloud storage buckets create gs://%s --project=%s", bucket.name, projectID)
	if region != "" {
		target += fmt.Sprintf(", location '%s'", region)
		manualCmd += fmt.Sprintf(" --location=%s", region)
	} else {
		target += ", default location"
	}
	manualCmd += " --public-access-prevention"
	if bucket.ownCredentials {
		target += ", using your local credentials rather than the credentials or impersonation set for the Terraform backend"
	}
	return target, manualCmd
}

// confirmBucketCreation asks before a missing state bucket is created. With
// --auto-approve it only announces the creation, as a warning if the bucket is
// created with other credentials than the ones Terraform will use.
func confirmBucketCreation(bucket stateBucket, projectID, region string) error {
	target, manualCmd := describeBucketCreation(bucket, projectID, region)
	if !flagAutoApprove {
		prompt := fmt.Sprintf("The required Terraform state bucket '%s' is missing. We can create it now in %s. For data safety, 'gcluster destroy' will not delete it later. You must delete it manually when done.\nAlternatively, you can create it manually via `%s` and then re-run this command.\nCreate it automatically? [y/N]: ", bucket.name, target, manualCmd)
		if !confirmActionFunc(prompt) {
			return fmt.Errorf("user aborted")
		}
		return nil
	}
	msg := fmt.Sprintf("The required Terraform state bucket '%s' is missing. Auto-approving creation in %s. Note: for data safety, 'gcluster destroy' will not delete it later. You must delete it manually when done.", bucket.name, target)
	if bucket.ownCredentials {
		logging.Warn("%s", msg)
	} else {
		logging.Info("%s", msg)
	}
	return nil
}
