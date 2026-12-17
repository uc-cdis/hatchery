package hatchery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/iam/iamiface"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// policyDoc is the shape of an IAM policy document, used to assert the generated
// JSON is well-formed rather than just string-matching it.
type policyDoc struct {
	Version   string `json:"Version"`
	Statement []struct {
		Effect    string          `json:"Effect"`
		Action    []string        `json:"Action"`
		Resource  []string        `json:"Resource"`
		Condition json.RawMessage `json:"Condition"`
	} `json:"Statement"`
}

func parsePolicy(t *testing.T, doc string) policyDoc {
	t.Helper()
	var parsed policyDoc
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("policy is not valid JSON: %v\ndocument: %s", err, doc)
	}
	for i, stmt := range parsed.Statement {
		if len(stmt.Resource) == 0 {
			t.Errorf("statement %d has an empty Resource list, which AWS rejects: %s", i, doc)
		}
	}
	return parsed
}

func TestBuildWorkspaceS3Policy(t *testing.T) {
	readOnly := SharedWorkspacePrefix{
		Name: "group-a", BucketName: "shared-bucket", Prefix: "group-a/", Permissions: []string{"read"},
	}
	writable := SharedWorkspacePrefix{
		Name: "group-b", BucketName: "shared-bucket", Prefix: "group-b/", Permissions: []string{"read", "write"},
	}
	library := &softwareLibraryAccess{BucketName: "library-bucket", Prefix: "software-library/"}

	t.Run("libraryOnly", func(t *testing.T) {
		// The squashfs-only case: no prefixes at all. This is the combination that
		// used to emit an empty Resource list and get rejected by AWS.
		doc := buildWorkspaceS3Policy(nil, library)
		parsed := parsePolicy(t, doc)

		if len(parsed.Statement) != 2 {
			t.Errorf("expected 2 statements (list + get), got %d: %s", len(parsed.Statement), doc)
		}
		if strings.Contains(doc, "s3:PutObject") || strings.Contains(doc, "s3:DeleteObject") {
			t.Errorf("software library access must be read-only, got: %s", doc)
		}
		if !strings.Contains(doc, `"arn:aws:s3:::library-bucket/software-library/*"`) {
			t.Errorf("expected object ARN scoped to the prefix, got: %s", doc)
		}
		// ListBucket is a bucket-level action, so the prefix must be expressed as a
		// condition; a prefixed resource ARN would deny listing entirely.
		if !strings.Contains(doc, `"s3:prefix":["software-library/*"]`) {
			t.Errorf("expected s3:prefix condition on ListBucket, got: %s", doc)
		}
		for _, stmt := range parsed.Statement {
			for _, res := range stmt.Resource {
				if res == "arn:aws:s3:::library-bucket" && stmt.Condition == nil {
					t.Errorf("bucket-level ListBucket should carry an s3:prefix condition: %s", doc)
				}
			}
		}
	})

	t.Run("libraryWithKMSKey", func(t *testing.T) {
		// An SSE-KMS bucket needs kms:Decrypt as well as s3:GetObject; without it
		// the mount succeeds and the read fails part way through.
		doc := buildWorkspaceS3Policy(nil, &softwareLibraryAccess{
			BucketName: "library-bucket",
			Prefix:     "software-library/",
			KMSKeyARN:  "arn:aws:kms:us-east-1:707767160287:key/abc-123",
		})
		parsed := parsePolicy(t, doc)

		var kmsActions []string
		for _, stmt := range parsed.Statement {
			for _, a := range stmt.Action {
				if strings.HasPrefix(a, "kms:") {
					kmsActions = append(kmsActions, a)
				}
			}
		}
		if len(kmsActions) == 0 {
			t.Errorf("expected kms actions for an encrypted bucket, got: %s", doc)
		}
		if !strings.Contains(doc, `"kms:Decrypt"`) {
			t.Errorf("expected kms:Decrypt, got: %s", doc)
		}
		if !strings.Contains(doc, "arn:aws:kms:us-east-1:707767160287:key/abc-123") {
			t.Errorf("expected the key ARN as the resource, got: %s", doc)
		}
		// Read-only: the workspace never writes to the library.
		for _, a := range kmsActions {
			if a == "kms:Encrypt" || a == "kms:GenerateDataKey" {
				t.Errorf("unexpected write-capable kms action %q: %s", a, doc)
			}
		}
	})

	t.Run("libraryWithoutKMSKeyOmitsKmsStatement", func(t *testing.T) {
		doc := buildWorkspaceS3Policy(nil, library)
		if strings.Contains(doc, "kms:") {
			t.Errorf("did not expect kms actions when no key is configured: %s", doc)
		}
	})

	t.Run("libraryOnlyNoPrefix", func(t *testing.T) {
		doc := buildWorkspaceS3Policy(nil, &softwareLibraryAccess{BucketName: "library-bucket"})
		parsePolicy(t, doc)

		// Whole-bucket listing: no condition to apply.
		if strings.Contains(doc, "s3:prefix") {
			t.Errorf("did not expect an s3:prefix condition for a root-mounted bucket: %s", doc)
		}
		if !strings.Contains(doc, `"arn:aws:s3:::library-bucket/*"`) {
			t.Errorf("expected whole-bucket object ARN, got: %s", doc)
		}
	})

	t.Run("sharedWorkspaceOnly", func(t *testing.T) {
		doc := buildWorkspaceS3Policy([]SharedWorkspacePrefix{readOnly, writable}, nil)
		parsePolicy(t, doc)

		if strings.Contains(doc, "library-bucket") {
			t.Errorf("library statements must not appear when the library is unused: %s", doc)
		}
		if !strings.Contains(doc, "s3:PutObject") {
			t.Errorf("expected write actions for the writable prefix: %s", doc)
		}
		// The bucket appears in both prefixes but should be listed once.
		if got := strings.Count(doc, `"arn:aws:s3:::shared-bucket"`); got != 1 {
			t.Errorf("expected the bucket ARN once, got %d: %s", got, doc)
		}
	})

	t.Run("both", func(t *testing.T) {
		doc := buildWorkspaceS3Policy([]SharedWorkspacePrefix{readOnly, writable}, library)
		parsePolicy(t, doc)

		if !strings.Contains(doc, "library-bucket") {
			t.Errorf("expected library access: %s", doc)
		}
		if !strings.Contains(doc, "shared-bucket") {
			t.Errorf("expected shared workspace access: %s", doc)
		}
		if !strings.Contains(doc, "s3:PutObject") {
			t.Errorf("expected write actions for the writable prefix: %s", doc)
		}
	})

	t.Run("neither", func(t *testing.T) {
		// Degenerate case; the caller avoids it, but it must not be malformed.
		doc := buildWorkspaceS3Policy(nil, nil)
		parsed := parsePolicy(t, doc)
		if len(parsed.Statement) != 0 {
			t.Errorf("expected no statements, got %d: %s", len(parsed.Statement), doc)
		}
	})

	t.Run("emptyLibraryBucketIgnored", func(t *testing.T) {
		doc := buildWorkspaceS3Policy(nil, &softwareLibraryAccess{})
		parsed := parsePolicy(t, doc)
		if len(parsed.Statement) != 0 {
			t.Errorf("a library with no bucket should contribute nothing, got: %s", doc)
		}
	})
}

// stubIAM records the calls made against it. Embedding iamiface.IAMAPI means only
// the three methods actually used need implementations.
type stubIAM struct {
	iamiface.IAMAPI
	roleExists      bool
	getRoleCalls    int
	createRoleCalls int
	putPolicyCalls  int
	lastPolicyDoc   string
	lastTrustPolicy string
	putPolicyErr    error
	createRoleErr   error
}

func (s *stubIAM) GetRole(*iam.GetRoleInput) (*iam.GetRoleOutput, error) {
	s.getRoleCalls++
	if s.roleExists {
		return &iam.GetRoleOutput{}, nil
	}
	return nil, awserr.New(iam.ErrCodeNoSuchEntityException, "not found", nil)
}

func (s *stubIAM) CreateRole(in *iam.CreateRoleInput) (*iam.CreateRoleOutput, error) {
	s.createRoleCalls++
	if in.AssumeRolePolicyDocument != nil {
		s.lastTrustPolicy = *in.AssumeRolePolicyDocument
	}
	if s.createRoleErr != nil {
		return nil, s.createRoleErr
	}
	return &iam.CreateRoleOutput{}, nil
}

func (s *stubIAM) PutRolePolicy(in *iam.PutRolePolicyInput) (*iam.PutRolePolicyOutput, error) {
	s.putPolicyCalls++
	if in.PolicyDocument != nil {
		s.lastPolicyDoc = *in.PolicyDocument
	}
	if s.putPolicyErr != nil {
		return nil, s.putPolicyErr
	}
	return &iam.PutRolePolicyOutput{}, nil
}

const testOIDCARN = "arn:aws:iam::123456789012:oidc-provider/oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE"

func TestEnsureWorkspaceIAMRoleWithClient(t *testing.T) {
	defer SetupAndTeardownTest()()
	library := &softwareLibraryAccess{BucketName: "library-bucket", Prefix: "software-library/"}

	t.Run("createsRoleWhenMissing", func(t *testing.T) {
		svc := &stubIAM{roleExists: false}
		arn, err := ensureWorkspaceIAMRoleWithClient(svc, "bob", "jupyter-pods", testOIDCARN, nil, library)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if svc.createRoleCalls != 1 {
			t.Errorf("expected CreateRole once, got %d", svc.createRoleCalls)
		}
		if svc.putPolicyCalls != 1 {
			t.Errorf("expected PutRolePolicy once, got %d", svc.putPolicyCalls)
		}
		// escapism() rewrites "-" as "-2d", so the namespace is not literal here.
		if want := "arn:aws:iam::123456789012:role/hatchery-shared-jupyter-2dpods-bob"; arn != want {
			t.Errorf("expected role ARN %q, got %q", want, arn)
		}
		// The trust policy must pin the SA that ensureWorkspaceServiceAccount creates.
		if !strings.Contains(svc.lastTrustPolicy, "system:serviceaccount:jupyter-pods:hatchery-shared-bob") {
			t.Errorf("trust policy does not pin the workspace service account: %s", svc.lastTrustPolicy)
		}
	})

	t.Run("skipsCreateWhenRoleExistsButStillConvergesPolicy", func(t *testing.T) {
		svc := &stubIAM{roleExists: true}
		if _, err := ensureWorkspaceIAMRoleWithClient(svc, "bob", "jupyter-pods", testOIDCARN, nil, library); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if svc.createRoleCalls != 0 {
			t.Errorf("expected no CreateRole for an existing role, got %d", svc.createRoleCalls)
		}
		// Unconditional PutRolePolicy is what lets existing roles pick up the new
		// library statements on the user's next launch.
		if svc.putPolicyCalls != 1 {
			t.Errorf("expected PutRolePolicy once, got %d", svc.putPolicyCalls)
		}
		if !strings.Contains(svc.lastPolicyDoc, "library-bucket") {
			t.Errorf("expected library access in the converged policy: %s", svc.lastPolicyDoc)
		}
	})

	t.Run("propagatesPutPolicyError", func(t *testing.T) {
		svc := &stubIAM{roleExists: true, putPolicyErr: fmt.Errorf("simulated failure")}
		if _, err := ensureWorkspaceIAMRoleWithClient(svc, "bob", "jupyter-pods", testOIDCARN, nil, library); err == nil {
			t.Error("expected an error when PutRolePolicy fails")
		}
	})
}

func TestEnsureWorkspaceServiceAccount(t *testing.T) {
	defer SetupAndTeardownTest()()
	const ns = "jupyter-pods"
	const roleARN = "arn:aws:iam::123456789012:role/hatchery-shared-jupyter-pods-bob"

	t.Run("createsWhenMissing", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		if err := ensureWorkspaceServiceAccount(context.Background(), clientset.CoreV1(), ns, "bob", roleARN); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sa, err := clientset.CoreV1().ServiceAccounts(ns).Get(context.Background(), "hatchery-shared-bob", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected the service account to exist: %v", err)
		}
		if got := sa.Annotations["eks.amazonaws.com/role-arn"]; got != roleARN {
			t.Errorf("expected role annotation %q, got %q", roleARN, got)
		}
	})

	t.Run("updatesExistingAndPreservesOtherAnnotations", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(&k8sv1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "hatchery-shared-bob",
				Namespace:   ns,
				Annotations: map[string]string{"unrelated": "keep-me", "eks.amazonaws.com/role-arn": "arn:aws:iam::123456789012:role/stale"},
			},
		})
		if err := ensureWorkspaceServiceAccount(context.Background(), clientset.CoreV1(), ns, "bob", roleARN); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sa, err := clientset.CoreV1().ServiceAccounts(ns).Get(context.Background(), "hatchery-shared-bob", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected the service account to exist: %v", err)
		}
		if got := sa.Annotations["eks.amazonaws.com/role-arn"]; got != roleARN {
			t.Errorf("expected the stale role annotation to be replaced, got %q", got)
		}
		if got := sa.Annotations["unrelated"]; got != "keep-me" {
			t.Errorf("expected unrelated annotations to survive, got %q", got)
		}
	})

	t.Run("surfacesNonNotFoundGetError", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		clientset.PrependReactor("get", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("simulated API failure")
		})
		// A transient error must not be mistaken for "does not exist" and turned
		// into a confusing AlreadyExists from the create path.
		if err := ensureWorkspaceServiceAccount(context.Background(), clientset.CoreV1(), ns, "bob", roleARN); err == nil {
			t.Error("expected the API error to be surfaced")
		}
	})
}

func TestResolveSoftwareLibraryBucket(t *testing.T) {
	defer SetupAndTeardownTest()()

	t.Run("perContainerOverrideWins", func(t *testing.T) {
		Config.Config.S3Config = S3Config{
			BucketName: "global-bucket", Region: "us-west-2",
			BucketPrefix: "global-lib/", KMSKeyARN: "arn:aws:kms:us-west-2:1:key/global",
		}
		got, err := resolveSoftwareLibraryBucket(SquashFSMountConfig{
			BucketName: "container-bucket", Region: "eu-west-1",
			BucketPrefix: "/lib/", KMSKeyARN: "arn:aws:kms:eu-west-1:1:key/container",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != "container-bucket" || got.Region != "eu-west-1" {
			t.Errorf("expected the container override to win, got %q / %q", got.Name, got.Region)
		}
		if got.Prefix != "lib/" {
			t.Errorf("expected a normalized prefix %q, got %q", "lib/", got.Prefix)
		}
		if got.KMSKeyARN != "arn:aws:kms:eu-west-1:1:key/container" {
			t.Errorf("expected the container KMS key, got %q", got.KMSKeyARN)
		}
	})

	t.Run("fallsBackToS3ConfigForEveryField", func(t *testing.T) {
		// s3-config is where these normally live, so a container that sets none of
		// them must inherit all of them.
		Config.Config.S3Config = S3Config{
			BucketName: "global-bucket", Region: "us-west-2",
			BucketPrefix: "/software-library/", KMSKeyARN: "arn:aws:kms:us-west-2:1:key/global",
		}
		got, err := resolveSoftwareLibraryBucket(SquashFSMountConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != "global-bucket" || got.Region != "us-west-2" {
			t.Errorf("expected the s3-config fallback, got %q / %q", got.Name, got.Region)
		}
		if got.Prefix != "software-library/" {
			t.Errorf("expected the s3-config prefix normalized, got %q", got.Prefix)
		}
		if got.KMSKeyARN != "arn:aws:kms:us-west-2:1:key/global" {
			t.Errorf("expected the s3-config KMS key, got %q", got.KMSKeyARN)
		}
	})

	t.Run("fieldsFallBackIndependently", func(t *testing.T) {
		// Overriding only the bucket must not drop the inherited key, or an
		// encrypted bucket would silently lose its decrypt grant.
		Config.Config.S3Config = S3Config{
			BucketName: "global-bucket", Region: "us-west-2",
			KMSKeyARN: "arn:aws:kms:us-west-2:1:key/global",
		}
		got, err := resolveSoftwareLibraryBucket(SquashFSMountConfig{BucketName: "container-bucket"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != "container-bucket" {
			t.Errorf("expected the container bucket, got %q", got.Name)
		}
		if got.Region != "us-west-2" {
			t.Errorf("expected the inherited region, got %q", got.Region)
		}
		if got.KMSKeyARN != "arn:aws:kms:us-west-2:1:key/global" {
			t.Errorf("expected the inherited KMS key, got %q", got.KMSKeyARN)
		}
	})

	t.Run("defaultsRegionWhenUnset", func(t *testing.T) {
		Config.Config.S3Config = S3Config{BucketName: "global-bucket"}
		got, err := resolveSoftwareLibraryBucket(SquashFSMountConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Region != defaultSTSRegion {
			t.Errorf("expected the region to default to %q, got %q", defaultSTSRegion, got.Region)
		}
		if got.KMSKeyARN != "" {
			t.Errorf("expected no KMS key when none is configured, got %q", got.KMSKeyARN)
		}
	})

	t.Run("errorsWhenNoBucketAnywhere", func(t *testing.T) {
		Config.Config.S3Config = S3Config{}
		if _, err := resolveSoftwareLibraryBucket(SquashFSMountConfig{}); err == nil {
			t.Error("expected an error when no bucket is configured")
		}
	})
}

func TestResolveOIDCProviderARN(t *testing.T) {
	defer SetupAndTeardownTest()()

	t.Run("prefersTopLevel", func(t *testing.T) {
		Config.Config.OIDCProviderARN = "arn:top-level"
		Config.Config.SharedWorkspace.OIDCProviderARN = "arn:legacy"
		if got := resolveOIDCProviderARN(); got != "arn:top-level" {
			t.Errorf("expected the top-level ARN, got %q", got)
		}
	})

	t.Run("fallsBackToSharedWorkspace", func(t *testing.T) {
		Config.Config.OIDCProviderARN = ""
		Config.Config.SharedWorkspace.OIDCProviderARN = "arn:legacy"
		if got := resolveOIDCProviderARN(); got != "arn:legacy" {
			t.Errorf("expected the legacy ARN, got %q", got)
		}
	})

	t.Run("emptyWhenNeitherSet", func(t *testing.T) {
		Config.Config.OIDCProviderARN = ""
		Config.Config.SharedWorkspace.OIDCProviderARN = ""
		if got := resolveOIDCProviderARN(); got != "" {
			t.Errorf("expected an empty ARN, got %q", got)
		}
	})
}

func TestSharedWorkspaceLabelValue(t *testing.T) {
	testCases := []struct {
		name     string
		userName string
		want     string
	}{
		// Already valid: unchanged, so labels on existing PVs/PVCs keep matching.
		{name: "lowercaseEmail", userName: "testuser@example.com", want: "testuser-40example-2ecom"},
		{name: "digitFirst", userName: "0000-0000-0000-0001", want: "0000-2d0000-2d0000-2d0001"},
		{name: "empty", userName: "", want: ""},
		// An uppercase first letter escapes to a leading "-", which is not a valid label value.
		{name: "uppercaseFirst", userName: "Testuser@example.com", want: "u_-54estuser-40example-2ecom"},
		{name: "punctuationFirst", userName: ".testuser@example.com", want: "u_-2etestuser-40example-2ecom"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := sharedWorkspaceLabelValue(tc.userName)
			if got != tc.want {
				t.Errorf("sharedWorkspaceLabelValue(%q) = %q, want %q", tc.userName, got, tc.want)
			}
			if errs := k8svalidation.IsValidLabelValue(got); len(errs) != 0 {
				t.Errorf("%q is not a valid label value: %v", got, errs)
			}
		})
	}

	t.Run("prefixedValueNeverCollidesWithAnotherUser", func(t *testing.T) {
		// "u" + escapism("Testuser...") would equal escapism("uTestuser...") without
		// the "_" separator, and one user's cleanup would then delete the other's PVCs.
		a := sharedWorkspaceLabelValue("Testuser@example.com")
		b := sharedWorkspaceLabelValue("uTestuser@example.com")
		if a == b {
			t.Errorf("distinct users share the label value %q", a)
		}
	})
}

// TestSharedWorkspaceLabelsAcceptedByAPIServer creates and cleans up shared
// workspace volumes for a user whose escaped name starts with "-". The fake
// clientset does not validate labels, so a reactor applies the API server's
// label-value rule on create; its List already rejects invalid selectors.
func TestSharedWorkspaceLabelsAcceptedByAPIServer(t *testing.T) {
	defer SetupAndTeardownTest()()
	const ns = "jupyter-pods"
	ctx := context.Background()

	clientset := fake.NewSimpleClientset()
	validateLabels := func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject()
		meta, ok := obj.(metav1.Object)
		if !ok {
			return false, nil, nil
		}
		for k, v := range meta.GetLabels() {
			if errs := k8svalidation.IsValidLabelValue(v); len(errs) != 0 {
				return true, nil, fmt.Errorf("invalid label %s=%q: %v", k, v, errs)
			}
		}
		return false, nil, nil
	}
	clientset.PrependReactor("create", "persistentvolumes", validateLabels)
	clientset.PrependReactor("create", "persistentvolumeclaims", validateLabels)

	prefix := SharedWorkspacePrefix{Name: "group-Project-A", BucketName: "test-bucket", Prefix: "Project-A/", Permissions: []string{"read"}}
	for _, user := range []string{"Testuser@example.com", "testuser@example.com"} {
		if err := createSharedWorkspacePVAndPVC(ctx, clientset.CoreV1(), user, ns, prefix); err != nil {
			t.Fatalf("creating shared workspace volumes for %q: %v", user, err)
		}
	}

	if err := cleanupUserSharedWorkspaces(ctx, clientset.CoreV1(), "Testuser@example.com", ns); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}

	pvcs, err := clientset.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing PVCs: %v", err)
	}
	if len(pvcs.Items) != 1 || pvcs.Items[0].Name != sharedPVCName("testuser@example.com", prefix.Name) {
		t.Errorf("cleanup should remove only the capitalized user's PVC, left: %v", pvcs.Items)
	}
	pvs, err := clientset.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing PVs: %v", err)
	}
	if len(pvs.Items) != 1 || pvs.Items[0].Name != sharedPVName("testuser@example.com", prefix.Name) {
		t.Errorf("cleanup should remove only the capitalized user's PV, left: %v", pvs.Items)
	}
}
