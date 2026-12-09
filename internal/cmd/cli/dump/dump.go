package dump

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/rancher/fleet/internal/config"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	errutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/rancher/fleet/internal/httputils"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/fleet/pkg/sharding"
)

type Options struct {
	FetchLimit          int64
	Namespace           string
	AllNamespaces       bool
	GitRepo             string
	Bundle              string
	HelmOp              string
	WithSecrets         bool
	WithSecretsMetadata bool
	WithContent         bool
	WithContentMetadata bool
}

func Create(ctx context.Context, cfg *rest.Config, path string, opt Options) error {
	c, err := createClient(cfg)
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	d, err := createDynamicClient(cfg)
	if err != nil {
		return fmt.Errorf("failed to create dynamic Kubernetes client: %w", err)
	}

	return CreateWithClients(ctx, cfg, d, c, path, opt)
}

func addObjectsToArchive(
	ctx context.Context,
	dynamic dynamic.Interface,
	logger logr.Logger,
	resource string,
	w *tar.Writer,
	opt Options,
) error {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: resource,
	}

	logger.V(1).Info("Fetching ...", "resource", rID.String())

	lo := metav1.ListOptions{Limit: opt.FetchLimit}
	for {
		var list *unstructured.UnstructuredList
		var err error

		// Apply namespace filtering when opt.Namespace is set and not in all-namespaces mode
		if opt.Namespace != "" && !opt.AllNamespaces {
			list, err = dynamic.Resource(rID).Namespace(opt.Namespace).List(ctx, lo)
		} else {
			list, err = dynamic.Resource(rID).List(ctx, lo)
		}

		if err != nil {
			return fmt.Errorf("failed to list %s: %w", resource, err)
		}

		for _, i := range list.Items {
			g, err := yaml.Marshal(&i)
			if err != nil {
				return fmt.Errorf("failed to marshal %s: %w", resource, err)
			}

			fileName := fmt.Sprintf("%s_%s_%s", resource, i.GetNamespace(), i.GetName())
			if err := addFileToArchive(g, fileName, w); err != nil {
				return err
			}
		}

		c := list.GetContinue()
		if c == "" {
			break
		}
		lo.Continue = c
	}

	return nil
}

func addFileToArchive(data []byte, name string, w *tar.Writer) error {
	if err := w.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0644,
		Typeflag: tar.TypeReg,
		ModTime:  time.Unix(0, 0),
		Size:     int64(len(data)),
	}); err != nil {
		return err
	}
	_, err := w.Write(data)

	return err
}

func addContentsToArchive(
	ctx context.Context,
	dynamic dynamic.Interface,
	logger logr.Logger,
	w *tar.Writer,
	metadataOnly bool,
	filterCfg *filterConfig,
	opt Options,
) error {
	if filterCfg.useFiltering && filterCfg.contentIDs == nil {
		// Filtering is active but no bundles were found, so there are no relevant contents to add.
		// contentIDs is nil (not collected) precisely when bundleNames was empty.
		return nil
	}

	// Convert to map for faster lookups
	var contentIDMap map[string]bool
	if filterCfg.contentIDs != nil {
		contentIDMap = make(map[string]bool, len(filterCfg.contentIDs))
		for _, id := range filterCfg.contentIDs {
			contentIDMap[id] = true
		}
		logger.Info("Filtering content resources", "contentIDs", len(filterCfg.contentIDs))
	}

	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "contents",
	}

	logger.V(1).Info("Fetching ...", "resource", rID.String())

	lo := metav1.ListOptions{Limit: opt.FetchLimit}
	for {
		list, err := dynamic.Resource(rID).List(ctx, lo)
		if err != nil {
			return fmt.Errorf("failed to list contents: %w", err)
		}

		for _, i := range list.Items {
			// Skip if filtering and this content ID is not in our filter set
			if contentIDMap != nil && !contentIDMap[i.GetName()] {
				continue
			}

			if metadataOnly {
				// Only strip the actual content (manifests), keep sha256sum and status as metadata
				i.Object["content"] = nil
			}

			g, err := yaml.Marshal(&i)
			if err != nil {
				return fmt.Errorf("failed to marshal content: %w", err)
			}

			fileName := "contents_" + i.GetName()
			if err := addFileToArchive(g, fileName, w); err != nil {
				return err
			}
		}

		c := list.GetContinue()
		if c == "" {
			break
		}
		lo.Continue = c
	}

	return nil
}

func addSecretsToArchive(
	ctx context.Context,
	dynamic dynamic.Interface,
	c client.Client,
	logger logr.Logger,
	w *tar.Writer,
	metadataOnly bool,
	filterCfg *filterConfig,
	opt Options,
) error {
	if filterCfg.useFiltering && len(filterCfg.secretNames) == 0 {
		// No secret names to filter, skip adding any secrets
		return nil
	}

	nss, err := getNamespaces(ctx, dynamic, logger, opt)
	if err != nil {
		return fmt.Errorf("failed to get relevant namespaces for secrets: %w", err)
	}

	// Convert secretNames to map for efficient lookup
	var secretNameMap map[string]bool
	if filterCfg.secretNames != nil {
		secretNameMap = make(map[string]bool, len(filterCfg.secretNames))
		for _, name := range filterCfg.secretNames {
			secretNameMap[name] = true
		}
	}

	// System namespaces that should never be filtered
	systemNamespaces := map[string]bool{
		"kube-system":               true,
		"default":                   true,
		config.DefaultNamespace:     true,
		"cattle-fleet-local-system": true,
	}

	var merr []error

nss:
	for _, ns := range nss {
		// Determine if we should filter secrets in this namespace
		shouldFilter := secretNameMap != nil && ns == opt.Namespace && !systemNamespaces[ns]

		var secrets corev1.SecretList
		for {
			if err := c.List(ctx, &secrets, client.InNamespace(ns), client.Limit(opt.FetchLimit), client.Continue(secrets.Continue)); err != nil {
				merr = append(merr, fmt.Errorf("failed to list secrets for namespace %q: %w", ns, err))
				continue nss
			}

			for _, secret := range secrets.Items {
				// Skip if filtering and this secret is not in our filter set
				if shouldFilter && !secretNameMap[secret.Name] {
					continue
				}
				if metadataOnly {
					secret.Data = nil
				}

				data, err := yaml.Marshal(&secret)
				if err != nil {
					merr = append(merr, fmt.Errorf("failed to marshal secret: %w", err))
					continue
				}

				fileName := fmt.Sprintf("secrets_%s_%s", secret.Namespace, secret.Name)
				if err := addFileToArchive(data, fileName, w); err != nil {
					merr = append(merr, fmt.Errorf("failed to add secret to archive: %w", err))
				}
			}

			if secrets.Continue == "" {
				break
			}
		}
	}

	return errutil.NewAggregate(merr)
}

// getNamespaces returns a list of namespaces relevant to the current context, containing:
// - kube-system
// - default
// - cattle-fleet-system
// - cattle-fleet-local-system
// - each cluster's namespace (only when not filtering by namespace)
// When namespace filtering is active (opt.Namespace is set and not AllNamespaces),
// returns only the filtered namespace plus system namespaces.
//
// TODO getNamespaces is called twice (for events and for secrets); consider caching the result.
func getNamespaces(ctx context.Context, dynamic dynamic.Interface, logger logr.Logger, opt Options) ([]string, error) {
	// Use a map to deduplicate namespaces
	nsMap := map[string]struct{}{
		"default":                   {},
		"kube-system":               {},
		config.DefaultNamespace:     {},
		"cattle-fleet-local-system": {},
	}

	// When filtering by namespace, just return the filtered namespace plus system namespaces
	if opt.Namespace != "" && !opt.AllNamespaces {
		nsMap[opt.Namespace] = struct{}{}

		// Convert map to slice and return early
		res := make([]string, 0, len(nsMap))
		for ns := range nsMap {
			res = append(res, ns)
		}
		return res, nil
	}

	// When not filtering, discover all cluster namespaces
	clusRscID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "clusters",
	}

	lo := metav1.ListOptions{Limit: opt.FetchLimit}
	for {
		clusters, err := dynamic.Resource(clusRscID).List(ctx, lo)
		if err != nil {
			return nil, fmt.Errorf("failed to list clusters: %w", err)
		}

		for _, i := range clusters.Items {
			var c fleet.Cluster
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(i.Object, &c); err != nil {
				logger.Error(
					fmt.Errorf("resource %v", i),
					"Skipping resource listed as cluster but with incompatible format; this should not happen",
				)
				continue
			}

			nsMap[c.Namespace] = struct{}{}
		}

		c := clusters.GetContinue()
		if c == "" {
			break
		}
		lo.Continue = c
	}

	// Convert map to slice
	res := make([]string, 0, len(nsMap))
	for ns := range nsMap {
		res = append(res, ns)
	}
	slices.Sort(res)

	return res, nil
}

// addEventsToArchive determines which namespaces to fetch events from, and for each of those namespaces where events
// are found, writes a file named `events_<namespace>` into w.
func addEventsToArchive(
	ctx context.Context,
	d dynamic.Interface,
	c client.Client,
	logger logr.Logger,
	w *tar.Writer,
	opt Options,
) error {
	nss, err := getNamespaces(ctx, d, logger, opt)
	if err != nil {
		return fmt.Errorf("failed to get relevant namespaces for events: %w", err)
	}

	var merr []error

	for _, ns := range nss {
		err := func() error {
			// Create a temporary file to accumulate events. We need to do this because we need to know
			// the total size of the events for the tar header, but we want to fetch and write events
			// page by page to avoid keeping them all in memory.
			tmpFile, err := os.CreateTemp("", fmt.Sprintf("events_%s_*.json", ns))
			if err != nil {
				return fmt.Errorf("failed to create temp file for events in namespace %q: %w", ns, err)
			}
			defer os.Remove(tmpFile.Name()) // Clean up temp file
			defer tmpFile.Close()           // Close file handle

			var NSevts corev1.EventList
			foundEvents := false

			// Write events page by page to temp file
			writeErr := false
			for {
				if err := c.List(ctx, &NSevts, client.InNamespace(ns), client.Limit(opt.FetchLimit), client.Continue(NSevts.Continue)); err != nil {
					merr = append(merr, fmt.Errorf("failed to list events for namespace %q: %w", ns, err))
					writeErr = true
					break
				}

				for _, e := range NSevts.Items {
					je, err := json.Marshal(e)
					if err != nil {
						merr = append(merr, fmt.Errorf("failed to encode event into JSON: %w", err))
						continue
					}

					if foundEvents {
						if _, err := tmpFile.WriteString("\n"); err != nil {
							merr = append(merr, fmt.Errorf("failed to write newline to temp file: %w", err))
							writeErr = true
							break
						}
					}

					if _, err := tmpFile.Write(je); err != nil {
						merr = append(merr, fmt.Errorf("failed to write event to temp file: %w", err))
						writeErr = true
						break
					}
					foundEvents = true
				}

				if writeErr || NSevts.Continue == "" {
					break
				}
			}

			if writeErr {
				return nil
			}

			if !foundEvents {
				return nil
			}

			// Get file size
			fileInfo, err := tmpFile.Stat()
			if err != nil {
				return fmt.Errorf("failed to stat temp file for namespace %q: %w", ns, err)
			}

			// Seek back to beginning to read
			if _, err := tmpFile.Seek(0, 0); err != nil {
				return fmt.Errorf("failed to seek temp file for namespace %q: %w", ns, err)
			}

			// Write tar header
			if err := w.WriteHeader(&tar.Header{
				Name:     "events_" + ns,
				Mode:     0644,
				Typeflag: tar.TypeReg,
				ModTime:  time.Unix(0, 0),
				Size:     fileInfo.Size(),
			}); err != nil {
				return fmt.Errorf("failed to write tar header for events in namespace %q: %w", ns, err)
			}

			// Copy temp file to tar
			if _, err := io.Copy(w, tmpFile); err != nil {
				return fmt.Errorf("failed to copy events to archive for namespace %q: %w", ns, err)
			}

			return nil
		}()

		if err != nil {
			merr = append(merr, err)
		}
	}

	return errutil.NewAggregate(merr)
}

func addMetricsToArchive(ctx context.Context, c client.Client, logger logr.Logger, cfg *rest.Config, w *tar.Writer, opt Options) error {
	var monitoringSvcs []corev1.Service
	var svcs corev1.ServiceList
	for {
		opts := []client.ListOption{client.Limit(opt.FetchLimit), client.Continue(svcs.Continue)}

		if err := c.List(ctx, &svcs, opts...); err != nil {
			return fmt.Errorf("failed to list services for extracting metrics: %w", err)
		}

		for _, svc := range svcs.Items {
			if !strings.HasPrefix(svc.Name, "monitoring-") {
				continue
			}

			monitoringSvcs = append(monitoringSvcs, svc)
		}

		if svcs.Continue == "" {
			break
		}
	}

	if len(monitoringSvcs) == 0 {
		logger.Info("No monitoring services found; Fleet has probably been installed with metrics disabled.")

		return nil
	}

	// XXX: how about HelmOps? report missing svc?
	for _, svc := range monitoringSvcs {
		if err := addMetricsForService(ctx, c, logger, cfg, w, opt, &svc); err != nil {
			return err
		}
	}

	return nil
}

func addMetricsForService(
	ctx context.Context,
	c client.Client,
	logger logr.Logger,
	cfg *rest.Config,
	w *tar.Writer,
	opt Options,
	svc *corev1.Service,
) error {
	closeFn, port, httpCli, err := forwardPorts(ctx, cfg, logger, c, svc, opt)
	if err != nil {
		return fmt.Errorf("failed to forward ports: %w", err)
	}
	defer closeFn()

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		fmt.Sprintf("http://localhost:%d/metrics", port),
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to create request to metrics service: %w", err)
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("failed to get response from metrics service: %w", err)
	}
	defer func() {
		if resp.Body != nil {
			resp.Body.Close()
		}
	}()

	if resp.Body == nil {
		return fmt.Errorf("received empty response body from service %s/%s", svc.Namespace, svc.Name)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body from metrics service: %w", err)
	}

	logger.Info("Extracted metrics", "service", svc.Name)

	fileName := fmt.Sprintf("metrics_%s_%s", svc.Namespace, svc.Name)
	if err := addFileToArchive(data, fileName, w); err != nil {
		return fmt.Errorf("failed to write metrics to archive from service %s: %w", svc.Name, err)
	}

	return nil
}

func createClient(cfg *rest.Config) (client.Client, error) {
	c, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		return nil, err
	}

	return c, nil
}

func createDynamicClient(cfg *rest.Config) (dynamic.Interface, error) {
	di, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}

	return di, nil
}

// createDialer creates a dialer needed to build a port forwarder from the service svc.
// It involves identifying the pod exposed by svc, since building a port forwarder using the service's K8s API URL
// directly does not work.
func createDialer(ctx context.Context, cfg *rest.Config, c client.Client, svc *corev1.Service, opt Options) (httpstream.Dialer, *http.Client, error) {
	var (
		appLabel   string
		shardKey   string
		shardValue string
	)
	for k, v := range svc.Spec.Selector {
		switch k {
		case "app":
			appLabel = v
			continue
		case sharding.ShardingIDLabel, sharding.ShardingDefaultLabel:
			shardKey = k
			shardValue = v
			continue
		}
	}

	if appLabel == "" {
		return nil, nil, fmt.Errorf("no app label found on service %s/%s", svc.Namespace, svc.Name)
	}

	var selectedPod *corev1.Pod

	matchingLabels := client.MatchingLabels{
		"app": appLabel,
	}
	if shardKey != "" {
		matchingLabels[shardKey] = shardValue
	}
	var pods corev1.PodList
	for {
		opts := []client.ListOption{
			client.InNamespace(svc.Namespace),
			matchingLabels,
			client.Limit(opt.FetchLimit),
			client.Continue(pods.Continue),
		}

		if err := c.List(ctx, &pods, opts...); err != nil {
			return nil, nil, fmt.Errorf("failed to get pod behind service %s/%s: %w", svc.Namespace, svc.Name, err)
		}

		for _, p := range pods.Items {
			if selectedPod == nil {
				podCopy := p
				selectedPod = &podCopy
			} else {
				return nil, nil, fmt.Errorf("found more than one pod behind service %s/%s", svc.Namespace, svc.Name)
			}
		}

		if pods.Continue == "" {
			break
		}
	}

	if selectedPod == nil {
		return nil, nil, fmt.Errorf("no pod found behind service %s/%s", svc.Namespace, svc.Name)
	}

	pod := *selectedPod

	rt, up, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create upgrader for fetching metrics: %w", err)
	}

	u, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create dialer for fetching metrics because the API server URL could not be parsed: %w", err)
	}

	u.Path = path.Join(u.Path, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/portforward", pod.Namespace, pod.Name))

	u.Host = strings.TrimRight(u.Host, "/")

	httpCli := http.Client{
		Transport: httputils.UserAgentTransport{
			Next: rt,
		},
	}

	return spdy.NewDialerForStreaming(up, &httpCli, http.MethodPost, u), &httpCli, nil
}

// filterConfig holds the filtering configuration determined from options
type filterConfig struct {
	bundleNames []string
	contentIDs  []string
	secretNames []string
	// useFiltering indicates whether any filtering is active; It does so by checking if
	// opt.Namespace is set (and not in all-namespaces mode). Filtering by GitRepo, Bundle or HelmOp
	// also implies namespace filtering, so we don't need to check those separately here.
	//
	// If false, all bundles, contents, and secrets will be included. If true, it means at least a
	// namespace, but not necessarily a GitRepo, Bundle or HelmOp has been specified.
	useFiltering bool
}

// determineFilterConfig analyzes options and returns the appropriate filtering configuration
func determineFilterConfig(ctx context.Context, d dynamic.Interface, logger logr.Logger, opt Options) (*filterConfig, error) {
	cfg := &filterConfig{
		useFiltering: !opt.AllNamespaces && opt.Namespace != "",
	}

	if !cfg.useFiltering {
		return cfg, nil
	}

	var err error
	switch {
	case opt.Bundle != "":
		cfg.bundleNames, err = validateAndGetBundle(ctx, d, opt.Namespace, opt.Bundle)
		if err != nil {
			return nil, err
		}
		logger.Info("Filtering by Bundle", "namespace", opt.Namespace, "bundle", opt.Bundle)
	case opt.GitRepo != "":
		cfg.bundleNames, err = collectBundleNamesByGitRepo(ctx, d, opt.Namespace, opt.GitRepo, opt.FetchLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to collect bundle names for gitrepo %q: %w", opt.GitRepo, err)
		}
		logger.Info("Filtering by GitRepo", "namespace", opt.Namespace, "gitrepo", opt.GitRepo, "bundles", len(cfg.bundleNames))
	case opt.HelmOp != "":
		cfg.bundleNames, err = collectBundleNamesByHelmOp(ctx, d, opt.Namespace, opt.HelmOp, opt.FetchLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to collect bundle names for helmop %q: %w", opt.HelmOp, err)
		}
		logger.Info("Filtering by HelmOp", "namespace", opt.Namespace, "helmop", opt.HelmOp, "bundles", len(cfg.bundleNames))
	default:
		cfg.bundleNames, err = collectBundleNames(ctx, d, opt.Namespace, opt.FetchLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to collect bundle names: %w", err)
		}
		logger.Info("Filtering by namespace", "namespace", opt.Namespace, "bundles", len(cfg.bundleNames))
	}

	// Collect content IDs if content options are enabled
	if (opt.WithContent || opt.WithContentMetadata) && len(cfg.bundleNames) > 0 {
		cfg.contentIDs, err = collectContentIDs(ctx, d, opt.Namespace, cfg.bundleNames, opt.FetchLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to collect content IDs: %w", err)
		}
		logger.Info("Collected content IDs from bundles", "count", len(cfg.contentIDs))
	}

	// Collect secret names if secret options are enabled
	if (opt.WithSecrets || opt.WithSecretsMetadata) && len(cfg.bundleNames) > 0 {
		cfg.secretNames, err = collectSecretNames(ctx, d, logger, opt.Namespace, cfg.bundleNames, opt.GitRepo, opt.Bundle, opt.HelmOp, opt.FetchLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to collect secret names: %w", err)
		}
		logger.Info("Collected secret names from GitRepos/Bundles/HelmOps", "count", len(cfg.secretNames))
	}

	return cfg, nil
}

// validateAndGetBundle validates a bundle exists and returns it as a single-element slice
func validateAndGetBundle(ctx context.Context, d dynamic.Interface, namespace, bundleName string) ([]string, error) {
	exists, err := bundleExists(ctx, d, namespace, bundleName)
	if err != nil {
		return nil, fmt.Errorf("failed to check if bundle %q exists: %w", bundleName, err)
	}
	if !exists {
		return nil, fmt.Errorf("bundle %q does not exist in namespace %q", bundleName, namespace)
	}
	return []string{bundleName}, nil
}

// addFilteredGitReposAndBundles adds GitRepos and Bundles with appropriate filtering
func addFilteredGitReposAndBundles(ctx context.Context, d dynamic.Interface, logger logr.Logger, w *tar.Writer, cfg *filterConfig, opt Options) error {
	switch {
	case opt.GitRepo != "":
		// Add only the specific GitRepo
		if err := addObjectsWithNameFilter(ctx, d, logger, "gitrepos", w, []string{opt.GitRepo}, opt); err != nil {
			return fmt.Errorf("failed to add gitrepos to archive: %w", err)
		}
		// Add only bundles matching the collected bundle names
		if err := addObjectsWithNameFilter(ctx, d, logger, "bundles", w, cfg.bundleNames, opt); err != nil {
			return fmt.Errorf("failed to add bundles to archive: %w", err)
		}
	case opt.HelmOp != "":
		// HelmOp filter: skip GitRepos, add only bundles
		if err := addObjectsWithNameFilter(ctx, d, logger, "bundles", w, cfg.bundleNames, opt); err != nil {
			return fmt.Errorf("failed to add bundles to archive: %w", err)
		}
	case opt.Bundle != "":
		// Bundle filter: skip GitRepos, add only the specific Bundle
		if err := addObjectsWithNameFilter(ctx, d, logger, "bundles", w, cfg.bundleNames, opt); err != nil {
			return fmt.Errorf("failed to add bundles to archive: %w", err)
		}
	default:
		// No filter, add all gitrepos and bundles from namespace
		if err := addObjectsToArchive(ctx, d, logger, "gitrepos", w, opt); err != nil {
			return fmt.Errorf("failed to add gitrepos to archive: %w", err)
		}
		if err := addObjectsToArchive(ctx, d, logger, "bundles", w, opt); err != nil {
			return fmt.Errorf("failed to add bundles to archive: %w", err)
		}
	}
	return nil
}

// addOtherNamespaceResources adds resources that are not filtered by GitRepo/Bundle
func addOtherNamespaceResources(ctx context.Context, d dynamic.Interface, logger logr.Logger, w *tar.Writer, opt Options) error {
	otherNamespaceTypes := []string{
		"clusters",
		"clustergroups",
		"bundlenamespacemappings",
		"gitreporestrictions",
	}

	for _, t := range otherNamespaceTypes {
		if err := addObjectsToArchive(ctx, d, logger, t, w, opt); err != nil {
			return fmt.Errorf("failed to add %s to archive: %w", t, err)
		}
	}
	if err := addObjectsToArchive(ctx, d, logger, "policies", w, opt); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			logger.V(1).Info("Fleet Policies are not served by this Fleet version, skipping")
		case apierrors.IsForbidden(err):
			logger.Info("Skipping Fleet Policies: no permission to list them", "error", err.Error())
		default:
			return fmt.Errorf("failed to add policies to archive: %w", err)
		}
	}
	return nil
}

// addFilteredHelmOps adds HelmOps with appropriate filtering.
// HelmOps are namespace-scoped resources like GitRepos. They are:
//   - excluded entirely when filtering by GitRepo or Bundle,
//   - name-filtered when a specific HelmOp is requested, and
//   - otherwise included using namespace filtering only.
func addFilteredHelmOps(ctx context.Context, d dynamic.Interface, logger logr.Logger, w *tar.Writer, opt Options) error {
	switch {
	case opt.GitRepo != "" || opt.Bundle != "":
		// When filtering by GitRepo or Bundle, HelmOps are unrelated resources and must not be included.
		return nil
	case opt.HelmOp != "":
		// Add only the specific HelmOp
		if err := addObjectsWithNameFilter(ctx, d, logger, "helmops", w, []string{opt.HelmOp}, opt); err != nil {
			return fmt.Errorf("failed to add helmops to archive: %w", err)
		}
	default:
		// In unfiltered mode, HelmOps are namespace-scoped like GitRepos and use namespace filtering only.
		if err := addObjectsToArchive(ctx, d, logger, "helmops", w, opt); err != nil {
			return fmt.Errorf("failed to add helmops to archive: %w", err)
		}
	}
	return nil
}

// forwardPorts creates a port forwarder for svc.
// In case of success, it returns a non-zero port number on which the service is available, an HTTP client which can
// later be used to query the service on the forwarded port, and a closing function.
// It is the caller's responsibility to call that closing function to close the port forwarder once it is no longer
// needed.
func forwardPorts(
	ctx context.Context,
	cfg *rest.Config,
	logger logr.Logger,
	c client.Client,
	svc *corev1.Service,
	opt Options,
) (func(), int, *http.Client, error) {
	fail := func(fmtStr string, args ...any) (func(), int, *http.Client, error) {
		return func() {}, 0, nil, fmt.Errorf(fmtStr, args...)
	}

	if len(svc.Spec.Ports) == 0 {
		return fail("service %s/%s does not have any exposed ports", svc.Namespace, svc.Name)
	}

	svcPort := svc.Spec.Ports[0].Port

	dl, httpCli, err := createDialer(ctx, cfg, c, svc, opt)
	if err != nil {
		return fail("failed to create dialer for port forwarding for service %s/%s: %w", svc.Namespace, svc.Name, err)
	}

	basePort := 8000
	var closeFn func()
	var port int

	// Keep trying to set up a port forwarder if failures happen, for instance because the chosen port is already in use
	maxAttempts := 5
	i := 0
	for i < maxAttempts {
		prefix := fmt.Sprintf("attempt %d: ", i+1)

		// Note on the `nolint: gosec` comment below: We are looking for an available port number; this can afford to be
		// fairly predictable.
		r := rand.New(rand.NewSource(time.Now().UnixNano())) //nolint: gosec
		port = basePort + r.Intn(57535)                      // Highest possible port: 65534

		ports := []string{fmt.Sprintf("%d:%d", port, svcPort)}
		stopChan := make(chan struct{})
		readyChan := make(chan struct{})
		fwder, err := portforward.NewForStreaming(dl, ports, stopChan, readyChan, os.Stdout, os.Stderr)
		if err != nil {
			msg := "failed to create ports forwarder for fetching metrics"
			logger.Error(err, "%s%s", prefix, msg)

			if i < maxAttempts-1 {
				continue
			}

			return fail("%s%s: %w", prefix, msg, err)
		}

		errChan := make(chan error)

		go func() {
			if err := fwder.ForwardPorts(); err != nil {
				errChan <- err
			}
		}()

		closeFn = func() {
			fwder.Close()
			logger.Info("Closed port forwarding", "service", svc.Name, "port", port)
		}

		select {
		case <-readyChan:
			logger.Info("Port forwarding ready")
			i = maxAttempts // No need to keep trying
		case err = <-errChan:
			msg := "failed to forward ports for fetching metrics"
			logger.Error(err, "%s%s", prefix, msg)

			if i < maxAttempts-1 {
				i++
				continue
			}

			return fail("%s%s : %w", prefix, msg, err)
		}
	}

	return closeFn, port, httpCli, nil
}

// CreateWithClients creates a dump with namespace filtering support.
// When opt.Namespace is set and opt.AllNamespaces is false, it filters resources
// intelligently based on their relationships:
// - GitRepos, Bundles, ClusterGroups, etc. are filtered by namespace
// - BundleDeployments are filtered by bundle-namespace label
// - Clusters may be in the bundle namespace or other namespaces
func CreateWithClients(ctx context.Context, cfg *rest.Config, d dynamic.Interface, c client.Client, path string, opt Options) error {
	logger := log.FromContext(ctx).WithName("fleet-dump")

	tgz, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", path, err)
	}
	defer tgz.Close()

	gz := gzip.NewWriter(tgz)
	defer gz.Close()
	w := tar.NewWriter(gz)
	defer w.Close()

	// Determine filtering configuration
	filterCfg, err := determineFilterConfig(ctx, d, logger, opt)
	if err != nil {
		return err
	}

	// Add GitRepos and Bundles with appropriate filtering
	if err := addFilteredGitReposAndBundles(ctx, d, logger, w, filterCfg, opt); err != nil {
		return err
	}

	// Add other namespace resources
	if err := addOtherNamespaceResources(ctx, d, logger, w, opt); err != nil {
		return err
	}

	// BundleDeployments: filter by bundle-namespace label when filtering
	if err := addBundleDeployments(ctx, d, logger, w, filterCfg, opt); err != nil {
		return fmt.Errorf("failed to add bundledeployments to archive: %w", err)
	}

	// HelmOps: add with appropriate filtering
	if err := addFilteredHelmOps(ctx, d, logger, w, opt); err != nil {
		return err
	}

	// Add contents if requested
	if opt.WithContent || opt.WithContentMetadata {
		contentMetadataOnly := opt.WithContentMetadata && !opt.WithContent
		if err := addContentsToArchive(ctx, d, logger, w, contentMetadataOnly, filterCfg, opt); err != nil {
			return fmt.Errorf("failed to add contents to archive: %w", err)
		}
	}

	// Add secrets if requested
	if opt.WithSecrets || opt.WithSecretsMetadata {
		secretsMetadataOnly := opt.WithSecretsMetadata && !opt.WithSecrets
		if err := addSecretsToArchive(ctx, d, c, logger, w, secretsMetadataOnly, filterCfg, opt); err != nil {
			return fmt.Errorf("failed to add secrets to archive: %w", err)
		}
	}

	// Add events
	if err := addEventsToArchive(ctx, d, c, logger, w, opt); err != nil {
		return fmt.Errorf("failed to add events to archive: %w", err)
	}

	// Add metrics
	if err := addMetricsToArchive(ctx, c, logger, cfg, w, opt); err != nil {
		return fmt.Errorf("failed to add metrics to archive: %w", err)
	}

	// Close archive
	if err := w.Close(); err != nil {
		return fmt.Errorf("failed to close tar writer: %w", err)
	}

	if err := gz.Close(); err != nil {
		return fmt.Errorf("failed to close gzip writer: %w", err)
	}

	if err := tgz.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", path, err)
	}

	return nil
}

// bundleExists checks if a bundle with the given name exists in the namespace
func bundleExists(ctx context.Context, d dynamic.Interface, namespace string, bundleName string) (bool, error) {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "bundles",
	}

	_, err := d.Resource(rID).Namespace(namespace).Get(ctx, bundleName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

// buildBundleNameSelector creates a label selector for filtering by bundle names.
// Returns a structured labels.Selector to prevent injection attacks from special characters in bundle names.
func buildBundleNameSelector(namespace string, bundleNames []string) (labels.Selector, error) {
	labelSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			"fleet.cattle.io/bundle-namespace": namespace,
		},
	}

	if len(bundleNames) > 0 {
		labelSelector.MatchExpressions = []metav1.LabelSelectorRequirement{
			{
				Key:      "fleet.cattle.io/bundle-name",
				Operator: metav1.LabelSelectorOpIn,
				Values:   bundleNames,
			},
		}
	}

	parsedSelector, err := metav1.LabelSelectorAsSelector(labelSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to build label selector: %w", err)
	}

	return parsedSelector, nil
}

// collectBundleNames fetches bundle names from the given namespace for filtering
func collectBundleNames(ctx context.Context, d dynamic.Interface, namespace string, fetchLimit int64) ([]string, error) {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "bundles",
	}

	var names []string
	lo := metav1.ListOptions{Limit: fetchLimit}

	for {
		list, err := d.Resource(rID).Namespace(namespace).List(ctx, lo)
		if err != nil {
			return nil, fmt.Errorf("failed to list bundles: %w", err)
		}

		for _, item := range list.Items {
			names = append(names, item.GetName())
		}

		if list.GetContinue() == "" {
			break
		}
		lo.Continue = list.GetContinue()
	}

	return names, nil
}

// collectBundleNamesByGitRepo fetches bundle names from the given namespace filtered by GitRepo name
func collectBundleNamesByGitRepo(ctx context.Context, d dynamic.Interface, namespace string, gitrepo string, fetchLimit int64) ([]string, error) {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "bundles",
	}

	var names []string
	lo := metav1.ListOptions{
		Limit:         fetchLimit,
		LabelSelector: "fleet.cattle.io/repo-name=" + gitrepo,
	}

	for {
		list, err := d.Resource(rID).Namespace(namespace).List(ctx, lo)
		if err != nil {
			return nil, fmt.Errorf("failed to list bundles: %w", err)
		}

		for _, item := range list.Items {
			names = append(names, item.GetName())
		}

		if list.GetContinue() == "" {
			break
		}
		lo.Continue = list.GetContinue()
	}

	return names, nil
}

// collectBundleNamesByHelmOp fetches bundle names from the given namespace filtered by HelmOp name
func collectBundleNamesByHelmOp(ctx context.Context, d dynamic.Interface, namespace string, helmop string, fetchLimit int64) ([]string, error) {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "bundles",
	}

	var names []string
	lo := metav1.ListOptions{
		Limit:         fetchLimit,
		LabelSelector: "fleet.cattle.io/fleet-helm-name=" + helmop,
	}

	for {
		list, err := d.Resource(rID).Namespace(namespace).List(ctx, lo)
		if err != nil {
			return nil, fmt.Errorf("failed to list bundles: %w", err)
		}

		for _, item := range list.Items {
			names = append(names, item.GetName())
		}

		if list.GetContinue() == "" {
			break
		}
		lo.Continue = list.GetContinue()
	}

	return names, nil
}

// collectContentIDs fetches content IDs referenced by BundleDeployments associated with bundles in the given namespace.
// It queries BundleDeployments across all namespaces using the fleet.cattle.io/bundle-namespace label selector,
// then extracts content names from the fleet.cattle.io/content-name label.
// When bundleNames is provided, filters to only those specific bundles.
func collectContentIDs(ctx context.Context, d dynamic.Interface, namespace string, bundleNames []string, fetchLimit int64) ([]string, error) {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "bundledeployments",
	}

	contentIDMap := make(map[string]bool)

	selector, err := buildBundleNameSelector(namespace, bundleNames)
	if err != nil {
		return nil, fmt.Errorf("failed to build bundle name selector: %w", err)
	}

	lo := metav1.ListOptions{
		Limit:         fetchLimit,
		LabelSelector: selector.String(),
	}

	for {
		// List BundleDeployments across all namespaces with the bundle-namespace label
		list, err := d.Resource(rID).List(ctx, lo)
		if err != nil {
			return nil, fmt.Errorf("failed to list bundledeployments: %w", err)
		}

		for _, item := range list.Items {
			// Extract the content-name label
			labels := item.GetLabels()
			if contentName, ok := labels["fleet.cattle.io/content-name"]; ok && contentName != "" {
				contentIDMap[contentName] = true
			}
		}

		if list.GetContinue() == "" {
			break
		}
		lo.Continue = list.GetContinue()
	}

	// Convert map to slice
	ids := make([]string, 0, len(contentIDMap))
	for id := range contentIDMap {
		ids = append(ids, id)
	}

	return ids, nil
}

// collectSecretNames collects secret names referenced by GitRepos, Bundles, and HelmOps in the specified namespace.
// It queries GitRepos for spec.helmSecretName, spec.helmSecretNameForPaths, and spec.clientSecretName,
// Bundles for spec.helm.valuesFrom[].secretKeyRef.name, and HelmOps for spec.helmSecretName.
//
// Filtering behavior:
// - When gitRepoName is provided: collects secrets from only that GitRepo and its bundles
// - When bundleFilterName is provided: collects secrets from only that Bundle (skips GitRepos)
// - When helmOpName is provided: collects secrets from only that HelmOp and its bundles
// - When none are provided (namespace filter only): collects secrets from all GitRepos, all HelmOps and all Bundles
//
// This ensures that when filtering by a specific resource, we only collect secrets referenced by
// that resource and its dependencies, avoiding leaking secrets from unrelated resources in the same namespace.
func collectSecretNames(ctx context.Context, d dynamic.Interface, logger logr.Logger, namespace string, bundleNames []string, gitRepoName, bundleFilterName, helmOpName string, fetchLimit int64) ([]string, error) {
	if namespace == "" {
		return nil, errors.New("namespace must be set when collecting secret names")
	}

	secretNameMap, err := getSecretNames(ctx, d, logger, namespace, gitRepoName, bundleFilterName, helmOpName, fetchLimit)
	if err != nil {
		return nil, err
	}

	// Fetch HelmOps if helmOpName is specified, or when filtering by namespace only
	if helmOpName != "" || (gitRepoName == "" && bundleFilterName == "") {
		helmOpRID := schema.GroupVersionResource{
			Group:    "fleet.cattle.io",
			Version:  "v1alpha1",
			Resource: "helmops",
		}

		collectHelmOpSecrets := func(item *unstructured.Unstructured) {
			var helmOp fleet.HelmOp
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &helmOp); err != nil {
				logger.Error(
					fmt.Errorf("resource %v", item),
					"Skipping resource listed as helmop but with incompatible format; this should not happen",
				)
				return
			}
			if helmOp.Spec.HelmSecretName != "" {
				secretNameMap[helmOp.Spec.HelmSecretName] = true
			}
		}

		if helmOpName != "" {
			item, err := d.Resource(helmOpRID).Namespace(namespace).Get(ctx, helmOpName, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to get helmop %q: %w", helmOpName, err)
			}
			if item != nil {
				collectHelmOpSecrets(item)
			}
		} else {
			lo := metav1.ListOptions{Limit: fetchLimit}
			for {
				list, err := d.Resource(helmOpRID).Namespace(namespace).List(ctx, lo)
				if err != nil {
					return nil, fmt.Errorf("failed to list helmops: %w", err)
				}
				for _, item := range list.Items {
					collectHelmOpSecrets(&item)
				}
				if list.GetContinue() == "" {
					break
				}
				lo.Continue = list.GetContinue()
			}
		}
	}

	// Fetch Bundles in the namespace
	bundleRID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: "bundles",
	}

	// Create a map for efficient bundle name filtering if needed
	var bundleNameMap map[string]bool
	if len(bundleNames) > 0 {
		bundleNameMap = make(map[string]bool, len(bundleNames))
		for _, name := range bundleNames {
			bundleNameMap[name] = true
		}
	}

	lo := metav1.ListOptions{Limit: fetchLimit}
	for {
		list, err := d.Resource(bundleRID).Namespace(namespace).List(ctx, lo)
		if err != nil {
			return nil, fmt.Errorf("failed to list bundles: %w", err)
		}

		for _, item := range list.Items {
			// Filter by bundle name if specified
			if bundleNameMap != nil && !bundleNameMap[item.GetName()] {
				continue
			}

			var bundle fleet.Bundle
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &bundle); err != nil {
				logger.Error(
					fmt.Errorf("resource %v", item),
					"Skipping resource listed as bundle but with incompatible format; this should not happen",
				)
				continue
			}

			if bundle.Spec.Helm != nil {
				for _, valuesFrom := range bundle.Spec.Helm.ValuesFrom {
					if valuesFrom.SecretKeyRef != nil && valuesFrom.SecretKeyRef.Name != "" {
						secretNameMap[valuesFrom.SecretKeyRef.Name] = true
					}
				}
			}
		}

		if list.GetContinue() == "" {
			break
		}
		lo.Continue = list.GetContinue()
	}

	// Convert map to slice
	names := make([]string, 0, len(secretNameMap))
	for name := range secretNameMap {
		names = append(names, name)
	}

	return names, nil
}

func getSecretNames(ctx context.Context, d dynamic.Interface, logger logr.Logger, namespace string, gitRepoName, bundleFilterName, helmOpName string, fetchLimit int64) (map[string]bool, error) {
	if namespace == "" {
		return nil, errors.New("namespace must be set when collecting secret names")
	}

	secretNameMap := make(map[string]bool)

	// Only fetch GitRepos if:
	// - We're filtering by a specific GitRepo (gitRepoName is set), OR
	// - We're filtering by namespace only (gitRepoName, bundleFilterName, and helmOpName are all empty)
	// Don't fetch GitRepos when filtering by Bundle or HelmOp only, since those resources already exist independently
	if gitRepoName != "" || (bundleFilterName == "" && helmOpName == "") {
		gitRepoRID := schema.GroupVersionResource{
			Group:    "fleet.cattle.io",
			Version:  "v1alpha1",
			Resource: "gitrepos",
		}

		collectGitRepoSecrets := func(item *unstructured.Unstructured) {
			var gitRepo fleet.GitRepo
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &gitRepo); err != nil {
				logger.Error(
					fmt.Errorf("resource %v", item),
					"Skipping resource listed as gitrepo but with incompatible format; this should not happen",
				)
				return
			}
			if gitRepo.Spec.HelmSecretName != "" {
				secretNameMap[gitRepo.Spec.HelmSecretName] = true
			}
			if gitRepo.Spec.HelmSecretNameForPaths != "" {
				secretNameMap[gitRepo.Spec.HelmSecretNameForPaths] = true
			}
			if gitRepo.Spec.ClientSecretName != "" {
				secretNameMap[gitRepo.Spec.ClientSecretName] = true
			}
		}

		if gitRepoName != "" {
			item, err := d.Resource(gitRepoRID).Namespace(namespace).Get(ctx, gitRepoName, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to get gitrepo %q: %w", gitRepoName, err)
			}
			if item != nil {
				collectGitRepoSecrets(item)
			}
		} else {
			lo := metav1.ListOptions{Limit: fetchLimit}
			for {
				list, err := d.Resource(gitRepoRID).Namespace(namespace).List(ctx, lo)
				if err != nil {
					return nil, fmt.Errorf("failed to list gitrepos: %w", err)
				}
				for _, item := range list.Items {
					collectGitRepoSecrets(&item)
				}
				if list.GetContinue() == "" {
					break
				}
				lo.Continue = list.GetContinue()
			}
		}
	}
	return secretNameMap, nil
}

// addBundleDeployments adds bundledeployment resources to the archive.
// When filtering by namespace, uses label selector for bundle-namespace.
// When bundleNames is provided, additionally filters by bundle-name.
func addBundleDeployments(ctx context.Context, d dynamic.Interface, logger logr.Logger, w *tar.Writer, filterCfg *filterConfig, opt Options) error {
	// If we are posed to filter by GitRepo/HelmOp/Bundle but ended up with no bundles, skip
	// adding any bundledeployments since they should not exist.
	if filterCfg.useFiltering && filterCfg.bundleNames == nil {
		// No bundles to filter, skip adding any bundledeployments
		return nil
	}

	// When filtering by namespace, use label selector for bundle-namespace
	if filterCfg.useFiltering {
		selector, err := buildBundleNameSelector(opt.Namespace, filterCfg.bundleNames)
		if err != nil {
			return fmt.Errorf("failed to build bundle name selector: %w", err)
		}
		return addObjectsWithLabelSelector(ctx, d, logger, "bundledeployments", w, selector, opt.FetchLimit)
	}
	return addObjectsToArchive(ctx, d, logger, "bundledeployments", w, opt)
}

// addObjectsWithNameFilter fetches specific resources by name using individual Get calls.
// This is more efficient than listing all resources and filtering client-side, especially
// when the number of names is small (the common case for --gitrepo, --helmop, --bundle).
func addObjectsWithNameFilter(ctx context.Context, d dynamic.Interface, logger logr.Logger, resource string, w *tar.Writer, names []string, opt Options) error {
	if len(names) == 0 {
		return nil
	}

	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: resource,
	}

	logger.V(1).Info("Fetching by name...", "resource", rID.String(), "names", len(names))

	for _, name := range names {
		obj, err := d.Resource(rID).Namespace(opt.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				logger.V(1).Info("Resource not found, skipping", "resource", resource, "name", name)
				continue
			}
			return fmt.Errorf("failed to get %s %q: %w", resource, name, err)
		}

		g, err := yaml.Marshal(obj)
		if err != nil {
			return fmt.Errorf("failed to marshal %s: %w", resource, err)
		}

		fileName := fmt.Sprintf("%s_%s_%s", resource, obj.GetNamespace(), obj.GetName())
		if err := addFileToArchive(g, fileName, w); err != nil {
			return err
		}
	}

	return nil
}

// addObjectsWithLabelSelector fetches resources using a label selector (across all namespaces)
func addObjectsWithLabelSelector(ctx context.Context, d dynamic.Interface, logger logr.Logger, resource string, w *tar.Writer, labelSelector labels.Selector, fetchLimit int64) error {
	rID := schema.GroupVersionResource{
		Group:    "fleet.cattle.io",
		Version:  "v1alpha1",
		Resource: resource,
	}

	selectorString := labelSelector.String()
	logger.V(1).Info("Fetching with label selector...", "resource", rID.String(), "labelSelector", selectorString)

	lo := metav1.ListOptions{
		Limit:         fetchLimit,
		LabelSelector: selectorString,
	}

	for {
		list, err := d.Resource(rID).List(ctx, lo)
		if err != nil {
			return fmt.Errorf("failed to list %s: %w", resource, err)
		}

		for _, i := range list.Items {
			g, err := yaml.Marshal(&i)
			if err != nil {
				return fmt.Errorf("failed to marshal %s: %w", resource, err)
			}

			fileName := fmt.Sprintf("%s_%s_%s", resource, i.GetNamespace(), i.GetName())
			if err := addFileToArchive(g, fileName, w); err != nil {
				return err
			}
		}

		c := list.GetContinue()
		if c == "" {
			break
		}
		lo.Continue = c
	}

	return nil
}
