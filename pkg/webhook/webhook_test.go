package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.uber.org/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubectl/pkg/scheme"

	"github.com/go-playground/webhooks/v6/azuredevops"
	"github.com/go-playground/webhooks/v6/bitbucket"
	bitbucketserver "github.com/go-playground/webhooks/v6/bitbucket-server"
	"github.com/go-playground/webhooks/v6/github"
	"github.com/go-playground/webhooks/v6/gitlab"
	"github.com/go-playground/webhooks/v6/gogs"
	"github.com/rancher/fleet/internal/mocks"
	v1alpha1 "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	cfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"net/http"
	"net/http/httptest"
	"testing"

	"gotest.tools/assert"
)

type errReader int

func (errReader) Read(p []byte) (n int, err error) {
	return 0, errors.New("ERROR READING")
}

func TestGetBranchTagFromRef(t *testing.T) {
	inputs := []string{
		"refs/heads/master",
		"refs/heads/test",
		"refs/head/foo",
		"refs/tags/v0.1.1",
		"refs/tags/v0.1.2",
		"refs/tag/v0.1.3",
	}

	outputs := [][]string{
		{"master", ""},
		{"test", ""},
		{"", ""},
		{"", "v0.1.1"},
		{"", "v0.1.2"},
		{"", ""},
	}

	for i, input := range inputs {
		branch, tag := getBranchTagFromRef(input)
		assert.Equal(t, branch, outputs[i][0])
		assert.Equal(t, tag, outputs[i][1])
	}
}

func TestAzureDevopsWebhook(t *testing.T) {
	const commit = "f00c3a181697bb3829a6462e931c7456bbed557b"
	const repoURL = "https://dev.azure.com/fleet/git-test/_git/git-test"
	gitRepo := &v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo:   repoURL,
			Branch: "main",
		},
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	client := cfake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(gitRepo, testWebhookSecret("")).WithStatusSubresource(gitRepo).Build()
	w := &Webhook{client: client}
	jsonBody := []byte(`{"subscriptionId":"xxx","notificationId":1,"id":"xxx","eventType":"git.push","publisherId":"tfs","message":{"text":"commit pushed","html":"commit pushed"},"detailedMessage":{"text":"pushed a commit to git-test"},"resource":{"commits":[{"commitId":"` + commit + `","author":{"name":"fleet","email":"fleet@suse.com","date":"2024-01-05T10:16:56Z"},"committer":{"name":"fleet","email":"fleet@suse.com","date":"2024-01-05T10:16:56Z"},"comment":"test commit","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/commits/f00c3a181697bb3829a6462e931c7456bbed557b"}],"refUpdates":[{"name":"refs/heads/main","oldObjectId":"135f8a827edae980466f72eef385881bb4e158d8","newObjectId":"` + commit + `"}],"repository":{"id":"xxx","name":"git-test","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx","project":{"id":"xxx","name":"git-test","url":"https://dev.azure.com/fleet/_apis/projects/xxx","state":"wellFormed","visibility":"unchanged","lastUpdateTime":"0001-01-01T00:00:00"},"defaultBranch":"refs/heads/main","remoteUrl":"` + repoURL + `"},"pushedBy":{"displayName":"Fleet","url":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx","_links":{"avatar":{"href":"https://dev.azure.com/fleet/_apis/GraphProfile/MemberAvatars/msa.xxxx"}},"id":"xxx","uniqueName":"fleet@suse.com","imageUrl":"https://dev.azure.com/fleet/_api/_common/identityImage?id=xxx","descriptor":"xxxx"},"pushId":22,"date":"2024-01-05T10:17:18.735088Z","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22","_links":{"self":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22"},"repository":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx"},"commits":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22/commits"},"pusher":{"href":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx"},"refs":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx/refs/heads/main"}}},"resourceVersion":"1.0","resourceContainers":{"collection":{"id":"xxx","baseUrl":"https://dev.azure.com/fleet/"},"account":{"id":"ec365173-fce3-4dfc-8fc2-950f0b5728b1","baseUrl":"https://dev.azure.com/fleet/"},"project":{"id":"xxx","baseUrl":"https://dev.azure.com/fleet/"}},"createdDate":"2024-01-05T10:17:26.0098694Z"}`)
	bodyReader := bytes.NewReader(jsonBody)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, repoURL, bodyReader)
	if err != nil {
		t.Errorf("unexpected err %v", err)
	}
	h := http.Header{}
	h.Add("X-Vss-Activityid", "xxx")
	req.Header = h
	signTestRequest(req, jsonBody)

	w.ServeHTTP(&responseWriter{}, req)

	updatedGitRepo := &v1alpha1.GitRepo{}
	err = client.Get(context.TODO(), types.NamespacedName{Name: gitRepo.Name, Namespace: gitRepo.Namespace}, updatedGitRepo)
	if err != nil {
		t.Errorf("unexpected err %v", err)
	}
	if updatedGitRepo.Status.WebhookCommit != commit {
		t.Errorf("expected webhook commit %v, but got %v", commit, updatedGitRepo.Status.WebhookCommit)
	}
}

func TestAzureDevopsWebhookWithURLSpacing(t *testing.T) {
	cases := []struct {
		name    string
		repoURL string
	}{
		{
			name:    "legacy URL",
			repoURL: "https://visualstudio.com/fleet/git%20test/_git/git%20test",
		},
		{
			name:    "newer URL",
			repoURL: "https://dev.azure.com/fleet/git%20test/_git/git%20test",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {

			const commit = "f00c3a181697bb3829a6462e931c7456bbed557b"
			gitRepo := &v1alpha1.GitRepo{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
				Spec: v1alpha1.GitRepoSpec{
					Repo:   c.repoURL,
					Branch: "main",
				},
			}
			scheme := runtime.NewScheme()
			utilruntime.Must(corev1.AddToScheme(scheme))
			utilruntime.Must(v1alpha1.AddToScheme(scheme))

			client := cfake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(gitRepo, testWebhookSecret("")).WithStatusSubresource(gitRepo).Build()
			w := &Webhook{client: client}
			jsonBody := []byte(`{"subscriptionId":"xxx","notificationId":1,"id":"xxx","eventType":"git.push","publisherId":"tfs","message":{"text":"commit pushed","html":"commit pushed"},"detailedMessage":{"text":"pushed a commit to git test"},"resource":{"commits":[{"commitId":"` + commit + `","author":{"name":"fleet","email":"fleet@suse.com","date":"2025-08-26T10:16:56Z"},"committer":{"name":"fleet","email":"fleet@suse.com","date":"2025-08-26T10:16:56Z"},"comment":"test commit","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/commits/f00c3a181697bb3829a6462e931c7456bbed557b"}],"refUpdates":[{"name":"refs/heads/main","oldObjectId":"135f8a827edae980466f72eef385881bb4e158d8","newObjectId":"` + commit + `"}],"repository":{"id":"xxx","name":"git test","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx","project":{"id":"xxx","name":"git test","url":"https://dev.azure.com/fleet/_apis/projects/xxx","state":"wellFormed","visibility":"unchanged","lastUpdateTime":"0001-01-01T00:00:00"},"defaultBranch":"refs/heads/main","remoteUrl":"` + c.repoURL + `"},"pushedBy":{"displayName":"Fleet","url":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx","_links":{"avatar":{"href":"https://dev.azure.com/fleet/_apis/GraphProfile/MemberAvatars/msa.xxxx"}},"id":"xxx","uniqueName":"fleet@suse.com","imageUrl":"https://dev.azure.com/fleet/_api/_common/identityImage?id=xxx","descriptor":"xxxx"},"pushId":22,"date":"2025-08-26T10:17:18.735088Z","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22","_links":{"self":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22"},"repository":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx"},"commits":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22/commits"},"pusher":{"href":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx"},"refs":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx/refs/heads/main"}}},"resourceVersion":"1.0","resourceContainers":{"collection":{"id":"xxx","baseUrl":"https://dev.azure.com/fleet/"},"account":{"id":"ec365173-fce3-4dfc-8fc2-950f0b5728b1","baseUrl":"https://dev.azure.com/fleet/"},"project":{"id":"xxx","baseUrl":"https://dev.azure.com/fleet/"}},"createdDate":"2025-08-26T10:17:26.0098694Z"}`)
			bodyReader := bytes.NewReader(jsonBody)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.repoURL, bodyReader)
			if err != nil {
				t.Errorf("unexpected err %v", err)
			}
			h := http.Header{}
			h.Add("X-Vss-Activityid", "xxx")
			req.Header = h
			signTestRequest(req, jsonBody)

			w.ServeHTTP(&responseWriter{}, req)

			updatedGitRepo := &v1alpha1.GitRepo{}
			err = client.Get(context.TODO(), types.NamespacedName{Name: gitRepo.Name, Namespace: gitRepo.Namespace}, updatedGitRepo)
			if err != nil {
				t.Errorf("unexpected err %v", err)
			}
			if updatedGitRepo.Status.WebhookCommit != commit {
				t.Errorf("expected webhook commit %v, but got %v", commit, updatedGitRepo.Status.WebhookCommit)
			}
		})
	}
}

func TestAzureDevopsWebhookWithURLMatching(t *testing.T) {
	const commit = "f00c3a181697bb3829a6462e931c7456bbed557b"
	const repoURL = "https://dev.azure.com/fleet/git-test/_git/git-test"

	// Should be matched to repoURL
	const remoteURL = "https://fleet.visualstudio.com/git-test/_git/git-test"

	gitRepo := &v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo:   repoURL,
			Branch: "main",
		},
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	client := cfake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(gitRepo, testWebhookSecret("")).WithStatusSubresource(gitRepo).Build()
	w := &Webhook{client: client}
	jsonBody := []byte(`{"subscriptionId":"xxx","notificationId":1,"id":"xxx","eventType":"git.push","publisherId":"tfs","message":{"text":"commit pushed","html":"commit pushed"},"detailedMessage":{"text":"pushed a commit to git test"},"resource":{"commits":[{"commitId":"` + commit + `","author":{"name":"fleet","email":"fleet@suse.com","date":"2025-08-26T10:16:56Z"},"committer":{"name":"fleet","email":"fleet@suse.com","date":"2025-08-26T10:16:56Z"},"comment":"test commit","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/commits/f00c3a181697bb3829a6462e931c7456bbed557b"}],"refUpdates":[{"name":"refs/heads/main","oldObjectId":"135f8a827edae980466f72eef385881bb4e158d8","newObjectId":"` + commit + `"}],"repository":{"id":"xxx","name":"git test","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx","project":{"id":"xxx","name":"git test","url":"https://dev.azure.com/fleet/_apis/projects/xxx","state":"wellFormed","visibility":"unchanged","lastUpdateTime":"0001-01-01T00:00:00"},"defaultBranch":"refs/heads/main","remoteUrl":"` + remoteURL + `"},"pushedBy":{"displayName":"Fleet","url":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx","_links":{"avatar":{"href":"https://dev.azure.com/fleet/_apis/GraphProfile/MemberAvatars/msa.xxxx"}},"id":"xxx","uniqueName":"fleet@suse.com","imageUrl":"https://dev.azure.com/fleet/_api/_common/identityImage?id=xxx","descriptor":"xxxx"},"pushId":22,"date":"2025-08-26T10:17:18.735088Z","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22","_links":{"self":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22"},"repository":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx"},"commits":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22/commits"},"pusher":{"href":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx"},"refs":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx/refs/heads/main"}}},"resourceVersion":"1.0","resourceContainers":{"collection":{"id":"xxx","baseUrl":"https://fleet.visualstudio.com/"},"account":{"id":"ec365173-fce3-4dfc-8fc2-950f0b5728b1","baseUrl":"https://fleet.visualstudio.com/"},"project":{"id":"xxx","baseUrl":"https://fleet.visualstudio.com/"}},"createdDate":"2025-08-26T10:17:26.0098694Z"}`)
	bodyReader := bytes.NewReader(jsonBody)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, repoURL, bodyReader)
	if err != nil {
		t.Errorf("unexpected err %v", err)
	}
	h := http.Header{}
	h.Add("X-Vss-Activityid", "xxx")
	req.Header = h
	signTestRequest(req, jsonBody)

	w.ServeHTTP(&responseWriter{}, req)

	updatedGitRepo := &v1alpha1.GitRepo{}
	err = client.Get(context.TODO(), types.NamespacedName{Name: gitRepo.Name, Namespace: gitRepo.Namespace}, updatedGitRepo)
	if err != nil {
		t.Errorf("unexpected err %v", err)
	}
	if updatedGitRepo.Status.WebhookCommit != commit {
		t.Errorf("expected webhook commit %v, but got %v", commit, updatedGitRepo.Status.WebhookCommit)
	}
}

func TestAzureDevopsWebhookWithSSHURL(t *testing.T) {
	const (
		commit            = "f00c3a181697bb3829a6462e931c7456bbed557b"
		gitRepoURL        = "git@ssh.dev.azure.com:v3/fleet/git-test/git-test"
		responseRemoteURL = "https://dev.azure.com/fleet/git-test/_git/git-test"
	)

	gitRepo := &v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo:   gitRepoURL,
			Branch: "main",
		},
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	client := cfake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(gitRepo, testWebhookSecret("")).WithStatusSubresource(gitRepo).Build()
	w := &Webhook{client: client}
	jsonBody := []byte(`{"subscriptionId":"xxx","notificationId":1,"id":"xxx","eventType":"git.push","publisherId":"tfs","message":{"text":"commit pushed","html":"commit pushed"},"detailedMessage":{"text":"pushed a commit to git-test"},"resource":{"commits":[{"commitId":"` + commit + `","author":{"name":"fleet","email":"fleet@suse.com","date":"2024-01-05T10:16:56Z"},"committer":{"name":"fleet","email":"fleet@suse.com","date":"2024-01-05T10:16:56Z"},"comment":"test commit","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/commits/f00c3a181697bb3829a6462e931c7456bbed557b"}],"refUpdates":[{"name":"refs/heads/main","oldObjectId":"135f8a827edae980466f72eef385881bb4e158d8","newObjectId":"` + commit + `"}],"repository":{"id":"xxx","name":"git-test","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx","project":{"id":"xxx","name":"git-test","url":"https://dev.azure.com/fleet/_apis/projects/xxx","state":"wellFormed","visibility":"unchanged","lastUpdateTime":"0001-01-01T00:00:00"},"defaultBranch":"refs/heads/main","remoteUrl":"` + responseRemoteURL + `"},"pushedBy":{"displayName":"Fleet","url":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx","_links":{"avatar":{"href":"https://dev.azure.com/fleet/_apis/GraphProfile/MemberAvatars/msa.xxxx"}},"id":"xxx","uniqueName":"fleet@suse.com","imageUrl":"https://dev.azure.com/fleet/_api/_common/identityImage?id=xxx","descriptor":"xxxx"},"pushId":22,"date":"2024-01-05T10:17:18.735088Z","url":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22","_links":{"self":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22"},"repository":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx"},"commits":{"href":"https://dev.azure.com/fleet/_apis/git/repositories/xxx/pushes/22/commits"},"pusher":{"href":"https://spsprodneu1.vssps.visualstudio.com/xxx/_apis/Identities/xxx"},"refs":{"href":"https://dev.azure.com/fleet/xxx/_apis/git/repositories/xxx/refs/heads/main"}}},"resourceVersion":"1.0","resourceContainers":{"collection":{"id":"xxx","baseUrl":"https://dev.azure.com/fleet/"},"account":{"id":"ec365173-fce3-4dfc-8fc2-950f0b5728b1","baseUrl":"https://dev.azure.com/fleet/"},"project":{"id":"xxx","baseUrl":"https://dev.azure.com/fleet/"}},"createdDate":"2024-01-05T10:17:26.0098694Z"}`)
	bodyReader := bytes.NewReader(jsonBody)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, responseRemoteURL, bodyReader)
	if err != nil {
		t.Errorf("unexpected err %v", err)
	}
	h := http.Header{}
	h.Add("X-Vss-Activityid", "xxx")
	req.Header = h
	signTestRequest(req, jsonBody)

	w.ServeHTTP(&responseWriter{}, req)

	updatedGitRepo := &v1alpha1.GitRepo{}
	err = client.Get(context.TODO(), types.NamespacedName{Name: gitRepo.Name, Namespace: gitRepo.Namespace}, updatedGitRepo)
	if err != nil {
		t.Errorf("unexpected err %v", err)
	}
	if updatedGitRepo.Status.WebhookCommit != commit {
		t.Errorf("expected webhook commit %v, but got %v", commit, updatedGitRepo.Status.WebhookCommit)
	}
}

const testSecretValue = "supersecretvalue"

// testWebhookSecret returns the global webhook secret, holding the same value
// for every provider except Bitbucket Cloud, so that signTestRequest can
// authenticate requests from those providers.
func testWebhookSecret(namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: namespace},
		Data: map[string][]byte{
			githubKey:          []byte(testSecretValue),
			gitlabKey:          []byte(testSecretValue),
			gogsKey:            []byte(testSecretValue),
			azureUsername:      []byte(testSecretValue),
			azurePassword:      []byte(testSecretValue),
			bitbucketServerKey: []byte(testSecretValue),
		},
	}
}

// signTestRequest authenticates req against testWebhookSecret.
func signTestRequest(req *http.Request, body []byte) {
	mac := hmac.New(sha256.New, []byte(testSecretValue))
	_, _ = mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))

	switch {
	case req.Header.Get("X-Github-Event") != "":
		req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
	case req.Header.Get("X-Gitlab-Event") != "":
		req.Header.Set("X-Gitlab-Token", testSecretValue)
	case req.Header.Get("X-Gogs-Event") != "":
		req.Header.Set("X-Gogs-Signature", sig)
	case req.Header.Get("X-Event-Key") != "":
		req.Header.Set("X-Hub-Signature", "sha256="+sig)
	default:
		req.SetBasicAuth(testSecretValue, testSecretValue)
	}
}

type responseWriter struct{}

func (r *responseWriter) Header() http.Header {
	return http.Header{}
}
func (r *responseWriter) Write([]byte) (int, error) {
	return 0, nil
}

func (r *responseWriter) WriteHeader(statusCode int) {}

func TestGitHubPingWebhook(t *testing.T) {
	const zenMessage = "Keep it logically awesome."
	const hookID = 123456

	// GitRepo creation
	gitRepo := &v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo:   "https://github.com/example/repo",
			Branch: "main",
		},
	}

	// Kubernetes scheme and client configuration
	sch := scheme.Scheme
	utilruntime.Must(corev1.AddToScheme(sch))
	utilruntime.Must(v1alpha1.AddToScheme(sch))

	client := cfake.NewClientBuilder().WithScheme(sch).WithRuntimeObjects(gitRepo).Build()

	// Webhook initialisation
	w := &Webhook{
		client:    client,
		namespace: "default",
	}

	// JSON payload for the ping event
	jsonBody := fmt.Appendf(nil, `{
		"zen": "%s",
		"hook_id": %d,
		"hook": {
			"type": "Repository",
			"id": %d,
			"name": "web",
			"active": true,
			"events": [
				"push",
				"pull_request"
			],
			"config": {
				"content_type": "json",
				"url": "https://github.com/example/repo"
			},
			"updated_at": "2020-01-01T00:00:00Z",
			"created_at": "2020-01-01T00:00:00Z",
			"url": "https://api.github.com/repos/example/repo/hooks/%d",
			"test_url": "https://api.github.com/repos/example/repo/hooks/%d/test",
			"ping_url": "https://api.github.com/repos/example/repo/hooks/%d/pings"
		}
	}`, zenMessage, hookID, hookID, hookID, hookID, hookID)

	// Request creation
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(jsonBody))
	if err != nil {
		t.Fatalf("Failed to create HTTP request: %v", err)
	}
	req.Header.Set("X-Github-Event", "ping")

	// request execution
	rr := httptest.NewRecorder()
	w.ServeHTTP(rr, req)

	// Verify the response status code is correct
	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
	}

	// Verify the response message is correct
	expectedResponse := "Webhook received successfully"
	if rr.Body.String() != expectedResponse {
		t.Errorf("handler returned unexpected body: got %v want %v", rr.Body, expectedResponse)
	}
}

func TestAuthErrorCodes(t *testing.T) {
	tests := map[string]struct {
		err               error
		expectedErrorCode int
	}{
		"gogs-verification": {
			err:               gogs.ErrHMACVerificationFailed,
			expectedErrorCode: http.StatusUnauthorized,
		},
		"gogs-no-verification": {
			err:               gogs.ErrInvalidHTTPMethod,
			expectedErrorCode: http.StatusMethodNotAllowed,
		},
		"github-verification": {
			err:               github.ErrHMACVerificationFailed,
			expectedErrorCode: http.StatusUnauthorized,
		},
		"github-no-verification": {
			err:               github.ErrEventNotFound,
			expectedErrorCode: http.StatusInternalServerError,
		},
		"gitlab-verification": {
			err:               gitlab.ErrGitLabTokenVerificationFailed,
			expectedErrorCode: http.StatusUnauthorized,
		},
		"gitlab-no-verification": {
			err:               gitlab.ErrMissingGitLabEventHeader,
			expectedErrorCode: http.StatusInternalServerError,
		},
		"bitbucket-verification": {
			err:               bitbucket.ErrUUIDVerificationFailed,
			expectedErrorCode: http.StatusUnauthorized,
		},
		"bitbucket-no-verification": {
			err:               bitbucket.ErrEventNotFound,
			expectedErrorCode: http.StatusInternalServerError,
		},
		"bitbucketserver-verification": {
			err:               bitbucketserver.ErrHMACVerificationFailed,
			expectedErrorCode: http.StatusUnauthorized,
		},
		"bitbucketserver-no-verification": {
			err:               bitbucketserver.ErrEventNotFound,
			expectedErrorCode: http.StatusInternalServerError,
		},
		"azure-verification": {
			err:               azuredevops.ErrBasicAuthVerificationFailed,
			expectedErrorCode: http.StatusUnauthorized,
		},
		"azure-no-verification": {
			err:               azuredevops.ErrInvalidHTTPMethod,
			expectedErrorCode: http.StatusMethodNotAllowed,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			errCode := getErrorCodeFromErr(test.err)

			if errCode != test.expectedErrorCode {
				t.Errorf("expected error code does not match. Got %d, expected %d", errCode, test.expectedErrorCode)
			}
		})
	}
}

func TestGitHubWrongSecret(t *testing.T) {
	// GitRepo creation
	gitRepo := &v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo:   "https://github.com/example/repo",
			Branch: "main",
		},
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      webhookSecretName,
			Namespace: "default",
		},
		Data: map[string][]byte{
			"github": []byte("badsecret"),
		},
	}

	// Kubernetes scheme and client configuration
	sch := scheme.Scheme
	err := v1alpha1.AddToScheme(sch)
	if err != nil {
		t.Fatalf("unable to add to scheme: %v", err)
	}
	client := cfake.NewClientBuilder().WithScheme(sch).WithRuntimeObjects(gitRepo, secret).Build()

	// Webhook initialisation
	w := &Webhook{
		client:    client,
		namespace: "default",
	}

	jsonBody := []byte(`
	{
	  "ref":"refs/heads/main",
	  "after":"af69d162de5a276abc86e0686b2b44033cd3f442",
	  "repository":{
		"html_url":"https://github.com/example/repo"
      }
    }`)

	// Request creation
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(jsonBody))
	if err != nil {
		t.Fatalf("Failed to create HTTP request: %v", err)
	}
	req.Header.Set("X-Github-Event", "push")

	// calculate the value to store in the X-Hub-Signature-256 header
	mac256 := hmac.New(sha256.New, []byte("supersecretvalue"))
	mac256.Write(jsonBody)
	sha256Signature := hex.EncodeToString(mac256.Sum(nil))
	req.Header.Set("X-Hub-Signature-256", "sha256="+sha256Signature)

	// request execution
	rr := httptest.NewRecorder()
	w.ServeHTTP(rr, req)

	// Verify the response status code is correct
	if status := rr.Code; status != http.StatusUnauthorized {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusUnauthorized)
	}
}

func TestNoWebhookSecretRejected(t *testing.T) {
	// No webhookSecretName Secret exists, and the GitRepo has no Spec.WebhookSecret set —
	// this is Fleet's default, out-of-the-box configuration.
	gitRepo := &v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo:   "https://github.com/example/repo",
			Branch: "main",
		},
	}

	sch := scheme.Scheme
	if err := v1alpha1.AddToScheme(sch); err != nil {
		t.Fatalf("unable to add to scheme: %v", err)
	}
	client := cfake.NewClientBuilder().WithScheme(sch).WithRuntimeObjects(gitRepo).WithStatusSubresource(gitRepo).Build()

	w := &Webhook{
		client:    client,
		namespace: "default",
	}

	const commit = "af69d162de5a276abc86e0686b2b44033cd3f442"
	jsonBody := []byte(`
	{
	  "ref":"refs/heads/main",
	  "after":"` + commit + `",
	  "repository":{
		"html_url":"https://github.com/example/repo"
      }
    }`)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(jsonBody))
	if err != nil {
		t.Fatalf("Failed to create HTTP request: %v", err)
	}
	req.Header.Set("X-Github-Event", "push")
	// Deliberately no X-Hub-Signature-256 header: an unauthenticated forged request.

	rr := httptest.NewRecorder()
	w.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusUnauthorized {
		t.Fatalf("handler returned wrong status code: got %v want %v", status, http.StatusUnauthorized)
	}

	updatedGitRepo := &v1alpha1.GitRepo{}
	if err := client.Get(context.TODO(), types.NamespacedName{Name: gitRepo.Name, Namespace: gitRepo.Namespace}, updatedGitRepo); err != nil {
		t.Fatalf("unexpected err %v", err)
	}
	if updatedGitRepo.Status.WebhookCommit != "" {
		t.Errorf("unauthenticated webhook request must not update the webhook commit, got %v", updatedGitRepo.Status.WebhookCommit)
	}
	if updatedGitRepo.Spec.PollingInterval != nil {
		t.Errorf("unauthenticated webhook request must not mutate Spec.PollingInterval, got %v", updatedGitRepo.Spec.PollingInterval)
	}
}

func TestFailedGitRepoDoesNotBlockOthers(t *testing.T) {
	// Both GitRepos match the payload and no global secret exists. The failing
	// one is listed first and its failure sets the response code, but the one
	// referencing a valid webhook secret is still patched if its commit changed.
	const commit = "af69d162de5a276abc86e0686b2b44033cd3f442"

	tests := map[string]struct {
		failingSecret string // Spec.WebhookSecret of the failing GitRepo
		failPatch     bool   // fail the status patch of the failing GitRepo
		wantStatus    int
		webhookCommit string // initial Status.WebhookCommit of the authenticated GitRepo
		wantPatched   bool
		// Secret reads: one per distinct secret, as GitRepos sharing a secret
		// share the authentication outcome. Defaults to 2.
		wantAuthed int
	}{
		"no secret": {
			wantStatus:  http.StatusUnauthorized,
			wantPatched: true,
		},
		// Same as a redelivery of an already processed push: the handler keeps
		// no state between requests, only the GitRepo status.
		"no secret, authenticated GitRepo already up to date": {
			wantStatus:    http.StatusUnauthorized,
			webhookCommit: commit,
			wantPatched:   false,
		},
		"broken secret": {
			failingSecret: "deleted-secret",
			wantStatus:    http.StatusInternalServerError,
			wantPatched:   true,
		},
		"signature mismatch": {
			failingSecret: "other-secret",
			wantStatus:    http.StatusUnauthorized,
			wantPatched:   true,
		},
		"status patch failure": {
			failingSecret: "own-secret",
			failPatch:     true,
			wantStatus:    http.StatusInternalServerError,
			wantPatched:   true,
			// both GitRepos use own-secret
			wantAuthed: 1,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			failing := &v1alpha1.GitRepo{
				ObjectMeta: metav1.ObjectMeta{Name: "a-failing", Namespace: "default"},
				Spec: v1alpha1.GitRepoSpec{
					Repo:          "https://github.com/example/repo",
					WebhookSecret: tt.failingSecret,
				},
			}
			authenticated := &v1alpha1.GitRepo{
				ObjectMeta: metav1.ObjectMeta{Name: "b-authenticated", Namespace: "default"},
				Spec: v1alpha1.GitRepoSpec{
					Repo:          "https://github.com/example/repo",
					WebhookSecret: "own-secret",
				},
				Status: v1alpha1.GitRepoStatus{WebhookCommit: tt.webhookCommit},
			}

			ownSecret := testWebhookSecret("default")
			ownSecret.Name = "own-secret"
			otherSecret := testWebhookSecret("default")
			otherSecret.Name = "other-secret"
			otherSecret.Data[githubKey] = []byte("anothervalue")

			sch := runtime.NewScheme()
			utilruntime.Must(corev1.AddToScheme(sch))
			utilruntime.Must(v1alpha1.AddToScheme(sch))

			authenticateCount := 0
			funcs := interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						authenticateCount++
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if tt.failPatch && obj.GetName() == failing.Name {
						return errors.New("status patch failed")
					}
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}
			client := cfake.NewClientBuilder().WithScheme(sch).
				WithRuntimeObjects(failing, authenticated, ownSecret, otherSecret).
				WithStatusSubresource(failing, authenticated).
				WithInterceptorFuncs(funcs).Build()
			w := &Webhook{client: client, namespace: "default"}

			body := []byte(`
			{
				"ref":"refs/heads/main",
				"after":"` + commit + `",
				"repository":{
					"html_url":"https://github.com/example/repo",
					"ssh_url":"git@github.com:example/repo.git",
					"another_url":"http:://github.com/me/repo"
				}
			}`)
			req, err := http.NewRequestWithContext(
				context.Background(),
				http.MethodPost, "/",
				bytes.NewReader(body),
			)
			if err != nil {
				t.Fatalf("Failed to create HTTP request: %v", err)
			}
			req.Header.Set("X-Github-Event", "push")
			signTestRequest(req, body)

			rr := httptest.NewRecorder()
			w.ServeHTTP(rr, req)

			if status := rr.Code; status != tt.wantStatus {
				t.Fatalf("handler returned wrong status code: got %v want %v", status, tt.wantStatus)
			}
			wantAuthed := tt.wantAuthed
			if wantAuthed == 0 {
				wantAuthed = 2
			}
			if authenticateCount != wantAuthed {
				t.Errorf("expected %d secret reads, one per distinct secret: got %d", wantAuthed, authenticateCount)
			}

			// LastWebhookTime and PollingInterval are only ever written by the
			// handler's status and spec patches, so they show whether a patch happened.
			for gitRepo, wantPatched := range map[string]bool{
				failing.Name:       false,
				authenticated.Name: tt.wantPatched,
			} {
				var got v1alpha1.GitRepo
				if err := client.Get(context.TODO(), types.NamespacedName{Name: gitRepo, Namespace: "default"}, &got); err != nil {
					t.Fatalf("unexpected err %v", err)
				}
				if patched := !got.Status.LastWebhookTime.IsZero(); patched != wantPatched {
					t.Errorf("gitrepo %s: status patched = %v, want %v", gitRepo, patched, wantPatched)
				}
				if patched := got.Spec.PollingInterval != nil; patched != wantPatched {
					t.Errorf("gitrepo %s: spec patched = %v, want %v", gitRepo, patched, wantPatched)
				}
				if wantPatched && got.Status.WebhookCommit != commit {
					t.Errorf("gitrepo %s: expected webhook commit %q, got %q", gitRepo, commit, got.Status.WebhookCommit)
				}
			}
		})
	}
}

func TestGitHubSecretAndCommitUpdated(t *testing.T) {
	expectedCommit := "af69d162de5a276abc86e0686b2b44033cd3f442"
	gitrepoSecretName := "gitrepoSecret"
	tests := map[string]struct {
		secretValueInRequest string
		globalSecret         bool
		gitrepoSecret        bool
		globalSecretKey      string
		globalSecretValue    string
		gitrepoSecretKey     string
		gitrepoSecretValue   string
		setSecretInGitrepo   bool
		expectedResCode      int
		expectedCommitUpdate bool
		// expectedSpecPatch is true only when the request was verified against an
		// actually configured secret; Spec.PollingInterval must never be mutated
		// by an unverified/unauthenticated request.
		expectedSpecPatch bool
	}{
		"global-secret-ok-no-gitrepo-secret": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        false,
			globalSecretKey:      "github",
			globalSecretValue:    "supersecretvalue",
			gitrepoSecretKey:     "",
			gitrepoSecretValue:   "",
			setSecretInGitrepo:   false,
			expectedResCode:      http.StatusOK,
			expectedCommitUpdate: true,
			expectedSpecPatch:    true,
		},
		"global-secret-wrong-no-gitrepo-secret": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        false,
			globalSecretKey:      "github",
			globalSecretValue:    "bad-secret",
			gitrepoSecretKey:     "",
			gitrepoSecretValue:   "",
			setSecretInGitrepo:   false,
			expectedResCode:      http.StatusUnauthorized,
			expectedCommitUpdate: false,
		},
		"global-secret-ok-gitrepo-secret-ok": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        true,
			globalSecretKey:      "github",
			globalSecretValue:    "supersecretvalue",
			gitrepoSecretKey:     "github",
			gitrepoSecretValue:   "supersecretvalue",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusOK,
			expectedCommitUpdate: true,
			expectedSpecPatch:    true,
		},
		// does not matter that global secret is wrong because
		// gitrepo secret takes preference
		"global-secret-wrong-gitrepo-secret-ok": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        true,
			globalSecretKey:      "github",
			globalSecretValue:    "bad-secret",
			gitrepoSecretKey:     "github",
			gitrepoSecretValue:   "supersecretvalue",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusOK,
			expectedCommitUpdate: true,
			expectedSpecPatch:    true,
		},
		// does not matter that global secret is correct because
		// gitrepo secret takes preference
		"global-secret-ok-gitrepo-secret-wrong": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        true,
			globalSecretKey:      "github",
			globalSecretValue:    "supersecretvalue",
			gitrepoSecretKey:     "github",
			gitrepoSecretValue:   "bad-secret",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusUnauthorized,
			expectedCommitUpdate: false,
		},
		"no-global-secret-gitrepo-secret-wrong": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         false,
			gitrepoSecret:        true,
			globalSecretKey:      "",
			globalSecretValue:    "",
			gitrepoSecretKey:     "github",
			gitrepoSecretValue:   "bad-secret",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusUnauthorized,
			expectedCommitUpdate: false,
		},
		"no-global-secret-gitrepo-secret-ok": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         false,
			gitrepoSecret:        true,
			globalSecretKey:      "",
			globalSecretValue:    "",
			gitrepoSecretKey:     "github",
			gitrepoSecretValue:   "supersecretvalue",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusOK,
			expectedCommitUpdate: true,
			expectedSpecPatch:    true,
		},
		"global-secret-wrong-key-no-gitrepo-secret": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        false,
			globalSecretKey:      "github-bad-key",
			globalSecretValue:    "supersecretvalue",
			gitrepoSecretKey:     "",
			gitrepoSecretValue:   "",
			setSecretInGitrepo:   false,
			expectedResCode:      http.StatusInternalServerError,
			expectedCommitUpdate: false,
		},
		// does not matter that global secret is ok
		// because gitrepo secret takes preference
		"global-secret-ok-gitrepo-secret-wrong-key": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         true,
			gitrepoSecret:        true,
			globalSecretKey:      "github",
			globalSecretValue:    "supersecretvalue",
			gitrepoSecretKey:     "github-bad-key",
			gitrepoSecretValue:   "supersecretvalue",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusInternalServerError,
			expectedCommitUpdate: false,
		},
		// when no secret is defined we accept the payload
		"no-global-secret-no-gitrepo-secret": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         false,
			gitrepoSecret:        false,
			globalSecretKey:      "",
			globalSecretValue:    "",
			gitrepoSecretKey:     "",
			gitrepoSecretValue:   "",
			setSecretInGitrepo:   false,
			expectedResCode:      http.StatusUnauthorized,
			expectedCommitUpdate: false,
		},

		// when a referenced secret does not exist, we throw an error
		"no-global-secret-no-gitrepo-secret-secret-in-gitrepo": {
			secretValueInRequest: "supersecretvalue",
			globalSecret:         false,
			gitrepoSecret:        false,
			globalSecretKey:      "",
			globalSecretValue:    "",
			gitrepoSecretKey:     "",
			gitrepoSecretValue:   "",
			setSecretInGitrepo:   true,
			expectedResCode:      http.StatusInternalServerError,
			expectedCommitUpdate: false,
		},
	}
	for tc, tt := range tests {
		t.Run(tc, func(t *testing.T) {
			ctlr := gomock.NewController(t)
			mockClient := mocks.NewMockK8sClient(ctlr)

			gitRepo := &v1alpha1.GitRepo{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "gitrepoNamespace",
				},
				Spec: v1alpha1.GitRepoSpec{
					Repo:   "https://github.com/example/repo",
					Branch: "main",
				},
			}

			if tt.setSecretInGitrepo {
				gitRepo.Spec.WebhookSecret = gitrepoSecretName
			}

			// List GitRepos mock call
			mockClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
				func(ctx context.Context, list *v1alpha1.GitRepoList, opts ...client.ListOption) error {
					list.Items = append(list.Items, *gitRepo)
					return nil
				},
			)

			// call for secret
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, name types.NamespacedName, secret *corev1.Secret, _ ...any) error {
					// check that we're calling Get with the expected name and Namespace
					if tt.gitrepoSecret {
						if name.Name != gitrepoSecretName {
							t.Errorf("expecting calling secret Get with secret name %q, got %q", gitrepoSecretName, name.Name)
						}
						if name.Namespace != gitRepo.Namespace {
							t.Errorf("expecting calling secret Get with secret namespace %q, got %q", gitRepo.Namespace, name.Namespace)
						}
					} else if tt.globalSecret {
						// it expects the global secret name
						if name.Name != webhookSecretName {
							t.Errorf("expecting calling secret Get with secret name %q, got %q", webhookSecretName, name.Name)
						}
						// we're using "default" as the namespace for the webhook
						if name.Namespace != "default" {
							t.Errorf("expecting calling secret Get with secret namespace %q, got %q", "default", name.Namespace)
						}
					}
					if tt.gitrepoSecret {
						secret.Data = map[string][]byte{
							tt.gitrepoSecretKey: []byte(tt.gitrepoSecretValue),
						}
						return nil
					} else if tt.globalSecret {
						secret.Data = map[string][]byte{
							tt.globalSecretKey: []byte(tt.globalSecretValue),
						}
						return nil
					}

					// if no secret
					return apierrors.NewNotFound(schema.GroupResource{}, "")
				}).Times(1)

			// Status().Update() mock call
			if tt.expectedCommitUpdate {
				mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(ctx context.Context, name types.NamespacedName, gitrepo *v1alpha1.GitRepo, _ ...any) error {
						return nil
					})
				statusClient := mocks.NewMockStatusWriter(ctlr)

				mockClient.EXPECT().Status().Return(statusClient).Times(1)
				statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Do(
					func(ctx context.Context, repo *v1alpha1.GitRepo, _ client.Patch, opts ...any) {
						// check that the commit is the expected one
						if repo.Status.WebhookCommit != expectedCommit {
							t.Errorf("expecting gitrepo webhook commit %s, got %s", expectedCommit, repo.Status.WebhookCommit)
						}
						// PollingInterval must NOT be set via Status().Patch(); it uses a separate spec patch
						if repo.Spec.PollingInterval != nil {
							t.Errorf("PollingInterval must not appear in the status patch, got %s", repo.Spec.PollingInterval.Duration)
						}
					},
				).Times(1)
				// PollingInterval is nil on the GitRepo fixture; a separate spec Patch() must
				// follow only when the request was verified against an actually configured secret.
				if tt.expectedSpecPatch {
					mockClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Do(
						func(ctx context.Context, repo *v1alpha1.GitRepo, _ client.Patch, opts ...any) {
							if repo.Spec.PollingInterval == nil || repo.Spec.PollingInterval.Duration != time.Hour {
								t.Errorf("expecting polling interval 1h in spec patch, got %v", repo.Spec.PollingInterval)
							}
						},
					).Times(1)
				} else {
					mockClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				}
			}

			w := &Webhook{
				client:    mockClient,
				namespace: "default",
			}

			// we set only the values that we're going to use in the push event to make things simple
			jsonBody := fmt.Appendf(nil, `
			{
			  "ref":"refs/heads/main",
			  "after":"%s",
			  "repository":{
				"html_url":"https://github.com/example/repo"
			  }
			}`, expectedCommit)

			// Request creation
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(jsonBody))
			if err != nil {
				t.Fatalf("Failed to create HTTP request: %v", err)
			}
			req.Header.Set("X-Github-Event", "push")

			// calculate the value to store in the X-Hub-Signature-256 header
			mac256 := hmac.New(sha256.New, []byte(tt.secretValueInRequest))
			_, _ = mac256.Write(jsonBody)
			expectedMAC256 := hex.EncodeToString(mac256.Sum(nil))
			req.Header.Set("X-Hub-Signature-256", "sha256="+expectedMAC256)

			// request execution
			rr := httptest.NewRecorder()
			w.ServeHTTP(rr, req)

			// Verify the response status code is correct
			if status := rr.Code; status != tt.expectedResCode {
				t.Errorf("handler returned wrong status code: got %v want %v", status, tt.expectedResCode)
			}

			// Verify the response message is correct
			if tt.expectedResCode == http.StatusOK {
				expectedResponse := "succeeded"
				if rr.Body.String() != expectedResponse {
					t.Errorf("handler returned unexpected body: got %v want %v", rr.Body, expectedResponse)
				}
			}
		})
	}
}

func TestGitRepoURLMatch(t *testing.T) {
	expectedCommit := "af69d162de5a276abc86e0686b2b44033cd3f442"

	ignoredGitRepo := v1alpha1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gitrepo-which-should-be-ignored",
			Namespace: "my-namespace",
		},
		Spec: v1alpha1.GitRepoSpec{
			Repo: "https://github.com/example/repo-with-suffix",
		},
		Status: v1alpha1.GitRepoStatus{
			WebhookCommit: "12345abcdef", // different from expectedCommit
		},
	}

	cases := map[string]struct {
		gitRepos        []v1alpha1.GitRepo
		eventHeader     string
		eventValue      string
		body            string
		matchedRepoName string
	}{
		"web URL matches https repo": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "https://github.com/example/repo",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Github-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://github.com/example/repo"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"ssh URL matches scp-style repo on a different github host": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "git@github-ssh.example.com:example/repo.git",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Github-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://github.example.com/example/repo","ssh_url":"git@github-ssh.example.com:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"web and SSH URLs with IPv6 literal host match https repo": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "https://[fd00::5]:3000/example/repo",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Github-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://[fd00::5]:3000/example/repo","ssh_url":"git@[fd00::5]:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		// The web URL is on a different host than the SSH URL, so only the SSH
		// URL can match these GitRepos.
		"ssh URL with IPv6 literal host matches scp-style repo": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "git@[fd00::6]:example/repo.git",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Github-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://[fd00::5]:3000/example/repo","ssh_url":"git@[fd00::6]:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"ssh URL with IPv6 literal host matches ssh repo with port": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "ssh://git@[fd00::6]:2222/example/repo",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Github-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://[fd00::5]:3000/example/repo","ssh_url":"git@[fd00::6]:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		// Same host for web and SSH (e.g. github.com): the two URLs must be
		// deduplicated so the matching GitRepo is patched once, not twice.
		"web and SSH URLs on the same host match once": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "https://github.com/example/repo",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Github-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://github.com/example/repo","ssh_url":"git@github.com:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"ssh URL matches scp-style repo on a different gitlab host": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "git@gitlab-ssh.example.com:example/repo.git",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Gitlab-Event",
			eventValue:      "Push Hook",
			body:            `{"ref":"refs/heads/main","checkout_sha":"` + expectedCommit + `","project":{"web_url":"https://gitlab.example.com/example/repo","git_ssh_url":"git@gitlab-ssh.example.com:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"ssh URL matches scp-style repo on a gitlab tag push": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "git@gitlab-ssh.example.com:example/repo.git",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Gitlab-Event",
			eventValue:      "Tag Push Hook",
			body:            `{"ref":"refs/tags/v1.0.0","checkout_sha":"` + expectedCommit + `","project":{"web_url":"https://gitlab.example.com/example/repo","git_ssh_url":"git@gitlab-ssh.example.com:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"ssh URL matches scp-style repo on a different gogs host": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "intended-gitrepo",
						Namespace: "my-namespace",
					},
					Spec: v1alpha1.GitRepoSpec{
						Repo: "git@gogs-ssh.example.com:example/repo.git",
					},
					Status: v1alpha1.GitRepoStatus{
						WebhookCommit: "12345abcdef",
					},
				},
				ignoredGitRepo,
			},
			eventHeader:     "X-Gogs-Event",
			eventValue:      "push",
			body:            `{"ref":"refs/heads/main","after":"` + expectedCommit + `","repository":{"html_url":"https://gogs.example.com/example/repo","ssh_url":"git@gogs-ssh.example.com:example/repo.git"}}`,
			matchedRepoName: "intended-gitrepo",
		},
		"bitbucket server web and SSH URLs match once": {
			gitRepos: []v1alpha1.GitRepo{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "intended-gitrepo", Namespace: "my-namespace"},
					Spec:       v1alpha1.GitRepoSpec{Repo: "https://bitbucket.example.com/scm/proj/repo.git"},
					Status:     v1alpha1.GitRepoStatus{WebhookCommit: "12345abcdef"},
				},
				ignoredGitRepo,
			},
			eventHeader: "X-Event-Key",
			eventValue:  "repo:refs_changed",
			body: `{"repository":{"links":{"clone":[` +
				`{"name":"http","href":"https://bitbucket.example.com/scm/proj/repo.git"},` +
				`{"name":"ssh","href":"ssh://git@bitbucket.example.com:7999/proj/repo.git"}]}},` +
				`"changes":[{"refId":"refs/heads/main","toHash":"` + expectedCommit + `"}]}`,
			matchedRepoName: "intended-gitrepo",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctlr := gomock.NewController(t)
			mockClient := mocks.NewMockK8sClient(ctlr)

			gitRepos := tc.gitRepos
			mockClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
				func(ctx context.Context, list *v1alpha1.GitRepoList, opts ...client.ListOption) error {
					list.Items = append(list.Items, gitRepos...)
					return nil
				},
			)

			nn := types.NamespacedName{Name: webhookSecretName, Namespace: "my-namespace"}
			// The following calls should happen only _once_, for the GitRepo with the exact URL match, hence the explicit
			// `.Times(1)` calls.
			mockClient.EXPECT().Get(gomock.Any(), nn, gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ types.NamespacedName, secret *corev1.Secret, _ ...any) error {
					testWebhookSecret(nn.Namespace).DeepCopyInto(secret)
					return nil
				},
			).Times(1)

			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, name types.NamespacedName, gitrepo *v1alpha1.GitRepo, _ ...any) error {
					if name.Name != tc.matchedRepoName {
						t.Errorf("wrong gitrepo matched: expected %q, got %s", tc.matchedRepoName, name.Name)
					}
					return nil
				},
			).Times(1)

			statusClient := mocks.NewMockStatusWriter(ctlr)
			mockClient.EXPECT().Status().Return(statusClient).Times(1)
			statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Do(
				func(ctx context.Context, repo *v1alpha1.GitRepo, _ client.Patch, opts ...any) {
					if repo.Status.WebhookCommit != expectedCommit {
						t.Errorf("expecting gitrepo webhook commit %s, got %s", expectedCommit, repo.Status.WebhookCommit)
					}
					// PollingInterval must NOT be set via Status().Patch(); it uses a separate spec patch
					if repo.Spec.PollingInterval != nil {
						t.Errorf("PollingInterval must not appear in the status patch, got %s", repo.Spec.PollingInterval.Duration)
					}
				},
			).Times(1)
			// PollingInterval is unset on the matched GitRepo, so it is defaulted via a spec patch.
			mockClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader([]byte(tc.body)))
			if err != nil {
				t.Fatalf("Failed to create HTTP request: %v", err)
			}
			req.Header.Set(tc.eventHeader, tc.eventValue)
			signTestRequest(req, []byte(tc.body))

			rr := httptest.NewRecorder()
			w := &Webhook{
				client:    mockClient,
				namespace: "my-namespace",
			}
			w.ServeHTTP(rr, req)

			if status := rr.Code; status != http.StatusOK {
				t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
			}
		})
	}
}

func TestSSHURLToParsable(t *testing.T) {
	cases := map[string]struct {
		in       string
		expected string
	}{
		"empty":                 {in: "", expected: ""},
		"already https scheme":  {in: "https://github.com/owner/repo", expected: "https://github.com/owner/repo"},
		"scp-style with .git":   {in: "git@github-ssh.example.com:owner/repo.git", expected: "ssh://git@github-ssh.example.com/owner/repo"},
		"scp-style without git": {in: "git@github-ssh.example.com:owner/repo", expected: "ssh://git@github-ssh.example.com/owner/repo"},
		"already ssh scheme":    {in: "ssh://git@bitbucket.example.com:7999/proj/repo.git", expected: "ssh://git@bitbucket.example.com:7999/proj/repo"},
		"without user":          {in: "github-ssh.example.com:owner/repo.git", expected: ""},
		"without colon":         {in: "git@github-ssh.example.com", expected: ""},
		"empty path":            {in: "git@github-ssh.example.com:", expected: ""},
		"scp-style IPv6 host":   {in: "git@[fd00::5]:owner/repo.git", expected: "ssh://git@[fd00::5]/owner/repo"},
		"IPv6 host empty path":  {in: "git@[fd00::5]:", expected: ""},
		"unclosed IPv6 bracket": {in: "git@[fd00::5:owner/repo", expected: ""},
		"IPv6 host no colon":    {in: "git@[fd00::5]", expected: ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := sshURLToParsable(tc.in)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestErrorReadingRequest(t *testing.T) {
	ctlr := gomock.NewController(t)
	mockClient := mocks.NewMockK8sClient(ctlr)
	w := &Webhook{
		client:    mockClient,
		namespace: "default",
	}
	testRequest := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/something", errReader(0))
	rr := httptest.NewRecorder()
	w.ServeHTTP(rr, testRequest)

	// Verify the response status code is correct
	if status := rr.Code; status != http.StatusInternalServerError {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusInternalServerError)
	}
}

// TestGitHubWildcardURLDoesNotMatchUnintendedRepo verifies that regex metacharacters
// in a webhook payload's repo URL (e.g. a hostname or path of ".*") are treated as
// literals and do not accidentally match GitRepos whose URLs are unrelated to the
// webhook source.
func TestGitHubWildcardURLDoesNotMatchUnintendedRepo(t *testing.T) {
	tests := []struct {
		name           string
		gitRepoURL     string // the GitRepo's configured repo
		webhookRepoURL string // the repo URL embedded in the webhook payload
	}{
		{
			name:           "wildcard hostname does not match unrelated gitrepo",
			gitRepoURL:     "https://github.com/example/repo",
			webhookRepoURL: "https://.*/example/repo",
		},
		{
			name:           "wildcard path does not match unrelated gitrepo",
			gitRepoURL:     "https://github.com/example/repo",
			webhookRepoURL: "https://github.com/.*/.*",
		},
		{
			name:           "wildcard hostname and path do not match unrelated gitrepo",
			gitRepoURL:     "https://github.com/example/repo",
			webhookRepoURL: "https://.*/.*",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sch := runtime.NewScheme()
			if err := v1alpha1.AddToScheme(sch); err != nil {
				t.Fatalf("unable to add to scheme: %v", err)
			}
			utilruntime.Must(corev1.AddToScheme(sch))

			gitRepo := &v1alpha1.GitRepo{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
				},
				Spec: v1alpha1.GitRepoSpec{
					Repo:   tt.gitRepoURL,
					Branch: "main",
				},
			}
			fakeClient := cfake.NewClientBuilder().
				WithScheme(sch).
				WithRuntimeObjects(gitRepo).
				WithStatusSubresource(gitRepo).
				Build()

			w := &Webhook{client: fakeClient, namespace: "default"}

			commit := "af69d162de5a276abc86e0686b2b44033cd3f442"
			jsonBody := fmt.Appendf(nil, `{
				"ref": "refs/heads/main",
				"after": "%s",
				"repository": {"html_url": "%s"}
			}`, commit, tt.webhookRepoURL)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(jsonBody))
			if err != nil {
				t.Fatalf("failed to create request: %v", err)
			}
			req.Header.Set("X-Github-Event", "push")

			rr := httptest.NewRecorder()
			w.ServeHTTP(rr, req)

			updated := &v1alpha1.GitRepo{}
			if err := fakeClient.Get(context.TODO(), types.NamespacedName{Name: gitRepo.Name, Namespace: gitRepo.Namespace}, updated); err != nil {
				t.Fatalf("failed to get gitrepo: %v", err)
			}
			if rr.Code != http.StatusOK {
				t.Errorf("expected status %d, got %d", http.StatusOK, rr.Code)
			}
			if body := rr.Body.String(); body != "succeeded" {
				t.Errorf("expected body %q, got %q", "succeeded", body)
			}
			if updated.Status.WebhookCommit != "" {
				t.Errorf("expected WebhookCommit to remain empty (no match), but got %q", updated.Status.WebhookCommit)
			}
		})
	}
}
