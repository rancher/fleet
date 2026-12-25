package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-playground/webhooks/v6/azuredevops"
	"github.com/go-playground/webhooks/v6/bitbucket"
	bitbucketserver "github.com/go-playground/webhooks/v6/bitbucket-server"
	"github.com/go-playground/webhooks/v6/github"
	"github.com/go-playground/webhooks/v6/gitlab"
	"github.com/go-playground/webhooks/v6/gogs"
	gogsclient "github.com/gogits/go-gogs-client"

	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	webhookSecretName          = "gitjob-webhook" //nolint:gosec // this is a resource name
	webhookDefaultSyncInterval = 3600

	branchRefPrefix = "refs/heads/"
	tagRefPrefix    = "refs/tags/"
)

type Webhook struct {
	client    client.Client
	namespace string
	log       logr.Logger
}

func New(namespace string, client client.Client) (*Webhook, error) {
	webhook := &Webhook{
		client:    client,
		namespace: namespace,
		log:       ctrl.Log.WithName("webhook"),
	}

	return webhook, nil
}

// authenticate verifies the request against the webhook secret of gitrepo.
// It returns false without an error if no secret is configured for gitrepo,
// and an error if the secret cannot be read or the request does not match it.
func (w *Webhook) authenticate(ctx context.Context, r *http.Request, body []byte, gitrepo fleet.GitRepo) (bool, error) {
	secret, err := w.getSecret(ctx, gitrepo)
	if err != nil {
		return false, err
	}
	if secret == nil {
		return false, nil
	}
	// At this point we know that a secret is defined and exists.
	// Parse the request again (this time with secret)
	// We need to parse twice because in the first parsing we didn't
	// know the gitrepo associated with the webhook payload.
	// The first parsing is used to get the gitrepo and, if a secret is
	// defined in the gitrepo, it takes precedence over the global one.
	r.Body = io.NopCloser(bytes.NewBuffer(body))
	if _, err := parseWebhook(r, secret); err != nil {
		return false, err
	}
	return true, nil
}

// recordWebhookCommit stores revision as the GitRepo's webhook commit.
func (w *Webhook) recordWebhookCommit(ctx context.Context, gitrepo fleet.GitRepo, revision string) error {
	var gitRepoFromCluster fleet.GitRepo
	err := w.client.Get(
		ctx,
		types.NamespacedName{
			Name:      gitrepo.Name,
			Namespace: gitrepo.Namespace,
		}, &gitRepoFromCluster,
	)
	if err != nil {
		return err
	}
	orig := gitRepoFromCluster.DeepCopy()
	gitRepoFromCluster.Status.WebhookCommit = revision
	gitRepoFromCluster.Status.LastWebhookTime = metav1.Now()
	if err := w.client.Status().Patch(ctx, &gitRepoFromCluster, client.MergeFrom(orig)); err != nil {
		return err
	}
	// if PollingInterval is not set, set it to 1 hour to reduce polling load
	// now that a webhook handles commit notifications. Use a separate spec
	// patch because Status().Patch() only applies status subresource changes.
	if orig.Spec.PollingInterval == nil {
		specOrig := gitRepoFromCluster.DeepCopy()
		gitRepoFromCluster.Spec.PollingInterval = &metav1.Duration{
			Duration: webhookDefaultSyncInterval * time.Second,
		}
		if err := w.client.Patch(ctx, &gitRepoFromCluster, client.MergeFrom(specOrig)); err != nil {
			return err
		}
	}
	return nil
}

func (w *Webhook) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	// credit from https://github.com/argoproj/argo-cd/blob/97003caebcaafe1683e71934eb483a88026a4c33/util/webhook/webhook.go#L327-L350
	var payload any
	var err error
	ctx := r.Context()

	// copy the body of the request because we need to parse it twice if secrets are defined
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.logAndReturn(rw, err)
		return
	}

	switch {
	case r.Header.Get("X-Github-Event") == "ping":
		_, _ = rw.Write([]byte("Webhook received successfully"))
		return
	default:
		r.Body = io.NopCloser(bytes.NewBuffer(body))
		payload, err = parseWebhook(r, nil)
		if payload == nil && err == nil {
			w.log.V(1).Info("Ignoring unknown webhook event")
			return
		}
	}

	w.log.V(1).Info("Webhook payload", "payload", payload)

	if err != nil {
		w.logAndReturn(rw, err)
		return
	}

	revision, branch, _, repoURLs := parsePayload(payload)

	var gitRepoList fleet.GitRepoList
	err = w.client.List(ctx, &gitRepoList, &client.ListOptions{LabelSelector: labels.Everything()})
	if err != nil {
		w.logAndReturn(rw, err)
		return
	}

	hasPrecedence := func(authErr, err error) bool {
		return authErr == nil || getErrorCodeFromErr(err) > getErrorCodeFromErr(authErr)
	}

	// A payload can yield several URLs (e.g. a web URL and an SSH URL), and more
	// than one can match the same GitRepo (most commonly when the SSH host equals
	// the web host, github.com). Track the GitRepos already processed in `seen` so
	// each is processed once per request, no matter how many URLs resolve to it.
	seen := make(map[types.NamespacedName]struct{})
	type secretAuthResult struct {
		ok  bool
		err error
	}
	authBySecret := make(map[types.NamespacedName]secretAuthResult)
	var rejected int
	var authErr error // most severe authentication failure
	for _, repo := range repoURLs {
		u, err := url.Parse(repo)
		if err != nil {
			w.logAndReturn(rw, err)
			return
		}

		if u.EscapedPath() == "" {
			continue
		}
		path := strings.Replace(regexp.QuoteMeta(u.EscapedPath()[1:]), `/_git/`, `(/_git)?/`, 1)
		regexpStr := `(?i)(http://|https://|\w+@|ssh://(\w+@)?|git@(ssh\.)?)` + regexp.QuoteMeta(urlHost(u)) +
			"(:[0-9]+|)[:/](v\\d/)?" + path + "(\\.git)?$"
		repoRegexp, err := regexp.Compile(regexpStr)
		if err != nil {
			w.logAndReturn(rw, err)
			return
		}
		for _, gitrepo := range gitRepoList.Items {
			gitrepoResource := types.NamespacedName{Namespace: gitrepo.Namespace, Name: gitrepo.Name}
			if _, ok := seen[gitrepoResource]; ok {
				continue
			}
			if gitrepo.Spec.Revision != "" {
				continue
			}

			if !repoRegexp.MatchString(gitrepo.Spec.Repo) {
				continue
			}

			if gitrepo.Spec.Branch != "" {
				// we check if the branch from webhook matches gitrepo's branch
				if branch == "" || branch != gitrepo.Spec.Branch {
					continue
				}
			}

			if revision == "" {
				continue
			}
			seen[gitrepoResource] = struct{}{}
			// Authenticate the request against this GitRepo's secret, even if the
			// GitRepo is already up to date: the response depends on the outcome
			// for each matching GitRepo, not only for those that changed.
			key := w.secretKey(gitrepo)
			res, secretCached := authBySecret[key]
			if !secretCached {
				res.ok, res.err = w.authenticate(ctx, r, body, gitrepo)
				authBySecret[key] = res
			}
			if res.err != nil {
				// Skip only this GitRepo, like an unauthenticated one: a broken
				// secret on one GitRepo must not block the others.
				w.log.Error(res.err, "Webhook authentication failed",
					"gitrepo", gitrepo.Name,
					"namespace", gitrepo.Namespace,
				)
				if hasPrecedence(authErr, res.err) {
					authErr = res.err
				}
				continue
			}
			if !res.ok {
				// see #5297, #5712
				w.log.Info(
					"Rejected unauthenticated webhook call. Configure GitRepo.spec.webhookSecret or create the global \"gitjob-webhook\" secret to authenticate this GitRepo.",
					"gitrepo", gitrepo.Name,
					"namespace", gitrepo.Namespace,
				)
				// Skip only this GitRepo: other GitRepos matching the
				// same URL may have their own secret.
				rejected++
				continue
			}
			if gitrepo.Status.WebhookCommit != revision {
				if err := w.recordWebhookCommit(ctx, gitrepo, revision); err != nil {
					w.log.Error(err, "Failed to record webhook commit",
						"gitrepo", gitrepo.Name,
						"namespace", gitrepo.Namespace,
					)
					if hasPrecedence(authErr, err) {
						authErr = err
					}
				}
			}
		}
	}

	// Any failure on a matching GitRepo is reported, even if another GitRepo
	// verified the request and was updated.
	//
	//   rejected  authErr  response
	//   any       yes      error code from the most severe failure (500 over 401)
	//   ≥1        no       401   a matching GitRepo has no secret to verify with
	//   0         no       200   no failures, or no matching GitRepo
	if authErr != nil {
		http.Error(rw, "Webhook processing failed", getErrorCodeFromErr(authErr))
		return
	}
	if rejected > 0 {
		http.Error(rw, "Webhook secret required", http.StatusUnauthorized)
		return
	}
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte("succeeded"))
}

func HandleHooks(ctx context.Context, namespace string, client client.Client, clientCache cache.Cache) (http.Handler, error) {
	webhook, err := New(namespace, client)
	if err != nil {
		return nil, err
	}
	root := http.NewServeMux()
	root.Handle("/", webhook)

	return root, nil
}

func (w *Webhook) logAndReturn(rw http.ResponseWriter, err error) {
	w.log.Error(err, "Webhook processing failed")
	http.Error(rw, "Webhook processing failed", getErrorCodeFromErr(err))
}

// secretKey returns the webhook secret of gitrepo: the one named in its spec,
// which takes precedence, or else the global one (for backward compatibility).
func (w *Webhook) secretKey(gitrepo fleet.GitRepo) types.NamespacedName {
	if gitrepo.Spec.WebhookSecret != "" {
		return types.NamespacedName{Name: gitrepo.Spec.WebhookSecret, Namespace: gitrepo.Namespace}
	}
	return types.NamespacedName{Name: webhookSecretName, Namespace: w.namespace}
}

func (w *Webhook) getSecret(ctx context.Context, gitrepo fleet.GitRepo) (*corev1.Secret, error) {
	key := w.secretKey(gitrepo)
	mustExist := gitrepo.Spec.WebhookSecret != ""
	var secret corev1.Secret
	err := w.client.Get(ctx, key, &secret)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		if !mustExist {
			return nil, nil
		}
		return nil, fmt.Errorf("secret %q in namespace %q does not exist", key.Name, key.Namespace)
	}
	return &secret, nil
}

func getErrorCodeFromErr(err error) int {
	// check if the error is a verification of identity error
	// secret check, or basic credentials or token verification
	// depending on the provider
	switch {
	case
		errors.Is(err, gogs.ErrHMACVerificationFailed),
		errors.Is(err, github.ErrHMACVerificationFailed),
		errors.Is(err, gitlab.ErrGitLabTokenVerificationFailed),
		errors.Is(err, bitbucket.ErrUUIDVerificationFailed),
		errors.Is(err, bitbucketserver.ErrHMACVerificationFailed),
		errors.Is(err, azuredevops.ErrBasicAuthVerificationFailed):

		return http.StatusUnauthorized
	case
		errors.Is(err, gogs.ErrInvalidHTTPMethod),
		errors.Is(err, github.ErrInvalidHTTPMethod),
		errors.Is(err, gitlab.ErrInvalidHTTPMethod),
		errors.Is(err, bitbucket.ErrInvalidHTTPMethod),
		errors.Is(err, bitbucketserver.ErrInvalidHTTPMethod),
		errors.Is(err, azuredevops.ErrInvalidHTTPMethod):

		return http.StatusMethodNotAllowed
	}
	return http.StatusInternalServerError
}

// git ref docs: https://git-scm.com/book/en/v2/Git-Internals-Git-References
func getBranchTagFromRef(ref string) (string, string) {
	if after, ok := strings.CutPrefix(ref, branchRefPrefix); ok {
		return after, ""
	}

	if after, ok := strings.CutPrefix(ref, tagRefPrefix); ok {
		return "", after
	}

	return "", ""
}

// sshURLToParsable converts an scp-style git remote such as
// "git@github-ssh.example.com:owner/repo.git" into an "ssh://" URL that
// net/url can parse, so the webhook matching loop can extract its hostname and
// path.
func sshURLToParsable(raw string) string {
	if raw == "" {
		return ""
	}
	// Drop a trailing ".git" so the "(\.git)?$" in the match regexp stays
	// optional and matches GitRepos configured with or without the suffix.
	// This must happen before the "://" check so it applies to both scp-style
	// remotes and ready-made "ssh://" URLs.
	raw = strings.TrimSuffix(raw, ".git")
	if strings.Contains(raw, "://") {
		return raw
	}
	user, rest, ok := strings.Cut(raw, "@")
	if !ok {
		return ""
	}
	host, path, ok := cutSCPHost(rest)
	if !ok {
		return ""
	}
	if path == "" {
		// skip if git URL has no path
		return ""
	}
	return fmt.Sprintf("ssh://%s@%s/%s", user, host, path)
}

// parsePayload extracts git information from a request payload, depending on its type.
// Returns a revision, branch, tag and a slice of repo URLs.
func parsePayload(payload any) (revision, branch, tag string, repoURLs []string) {
	// credit from https://github.com/argoproj/argo-cd/blob/97003caebcaafe1683e71934eb483a88026a4c33/util/webhook/webhook.go#L84-L87
	switch t := payload.(type) {
	case github.PushPayload:
		branch, tag = getBranchTagFromRef(t.Ref)
		revision = t.After
		repoURLs = append(repoURLs, t.Repository.HTMLURL)
		if sshURL := sshURLToParsable(t.Repository.SSHURL); sshURL != "" {
			repoURLs = append(repoURLs, sshURL)
		}
	case gitlab.PushEventPayload:
		branch, tag = getBranchTagFromRef(t.Ref)
		revision = t.CheckoutSHA
		repoURLs = append(repoURLs, t.Project.WebURL)
		if sshURL := sshURLToParsable(t.Project.GitSSHURL); sshURL != "" {
			repoURLs = append(repoURLs, sshURL)
		}
	case gitlab.TagEventPayload:
		branch, tag = getBranchTagFromRef(t.Ref)
		revision = t.CheckoutSHA
		repoURLs = append(repoURLs, t.Project.WebURL)
		if sshURL := sshURLToParsable(t.Project.GitSSHURL); sshURL != "" {
			repoURLs = append(repoURLs, sshURL)
		}
	// https://support.atlassian.com/bitbucket-cloud/docs/event-payloads/#Push
	case bitbucket.RepoPushPayload:
		repoURLs = append(repoURLs, t.Repository.Links.HTML.Href)
		if len(t.Push.Changes) == 0 {
			break
		}

		change := t.Push.Changes[0]
		revision = change.New.Target.Hash
		switch change.New.Type {
		case "branch":
			branch = change.New.Name
		case "tag":
			tag = change.New.Name
		}
	case bitbucketserver.RepositoryReferenceChangedPayload:
		for _, l := range t.Repository.Links["clone"].([]any) {
			link := l.(map[string]any)
			if link["name"] == "http" {
				repoURLs = append(repoURLs, link["href"].(string))
			}
			if link["name"] == "ssh" {
				repoURLs = append(repoURLs, link["href"].(string))
			}
		}
		for _, change := range t.Changes {
			revision = change.ToHash
			branch, tag = getBranchTagFromRef(change.ReferenceID)
			break
		}
	case gogsclient.PushPayload:
		repoURLs = append(repoURLs, t.Repo.HTMLURL)
		if sshURL := sshURLToParsable(t.Repo.SSHURL); sshURL != "" {
			repoURLs = append(repoURLs, sshURL)
		}
		branch, tag = getBranchTagFromRef(t.Ref)
		revision = t.After
	case azuredevops.GitPushEvent:
		repoURLs = append(repoURLs, t.Resource.Repository.RemoteURL)

		// This is to make sure that there's URL matching between:
		// 1. https://org.visualstudio.com/project/_git/repo
		// 2. https://dev.azure.com/org/project/_git/repo
		// As stated by Microsoft [here](https://learn.microsoft.com/en-us/azure/devops/release-notes/2018/sep-10-azure-devops-launch#switch-existing-organizations-to-use-the-new-domain-name-url)
		// There are multiple URLs formats and these may overlap in different areas of Azure DevOps
		for i, u := range repoURLs {
			parsed, err := url.Parse(u)
			if err != nil {
				continue
			}
			if strings.HasSuffix(parsed.Hostname(), ".visualstudio.com") {
				org, _, _ := strings.Cut(parsed.Hostname(), ".")
				parsed.Host = "dev.azure.com"
				// parsed.Path is prefixed with a slash, hence no need to add it to the formatting
				// string.
				parsed.Path = fmt.Sprintf("/%s%s", org, parsed.Path)
				repoURLs[i] = parsed.String()
			}
		}

		for _, refUpdate := range t.Resource.RefUpdates {
			branch, tag = getBranchTagFromRef(refUpdate.Name)
			revision = refUpdate.NewObjectID
			break
		}
	}

	return revision, branch, tag, repoURLs
}

// urlHost returns the hostname of u as it appears in a URL, without the port.
// IPv6 literals keep their brackets, so that a payload URL like
// "https://[fd00::5]:3000/org/repo" matches a GitRepo with the same URL.
func urlHost(u *url.URL) string {
	host := u.Hostname()
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// cutSCPHost splits the "host:path" part of an scp-style git remote. A
// bracketed IPv6 literal host, as in "[fd00::5]:org/repo", is split at the
// colon following the closing bracket rather than at the first colon.
func cutSCPHost(s string) (host, path string, ok bool) {
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]:")
		if end < 0 {
			return "", "", false
		}
		return s[:end+1], s[end+2:], true
	}
	return strings.Cut(s, ":")
}
