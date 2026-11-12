package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spf13/cobra"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/rancher/fleet/internal/bundlereader"
	command "github.com/rancher/fleet/internal/cmd"
	"github.com/rancher/fleet/internal/cmd/cli/apply"
	"github.com/rancher/fleet/internal/cmd/cli/writer"
	ssh "github.com/rancher/fleet/internal/ssh"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	typedv1core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
)

type readFile func(name string) ([]byte, error)

// NewApply returns a subcommand to create bundles from directories
func NewApply() *cobra.Command {
	cmd := command.Command(&Apply{}, cobra.Command{
		Use:   "apply [flags] BUNDLE_NAME PATH...",
		Short: "Create bundles from directories, and output them or apply them on a cluster",
		Long: `Create bundles from directories, and output them or apply them on a cluster.

Helm valuesFiles paths are relative to the bundle directory and must stay within
the nearest ancestor directory containing a .git directory. Submodule .git files
are passed, so submodules can use values files of the enclosing checkout.
Without a .git entry, they must stay within the current working directory, or
the bundle directory if it is outside. Absolute paths, paths into
.git metadata, and symlinks escaping these boundaries are rejected. Within a
checkout, the working directory does not determine the boundary.`,
	})

	registerLoggingAndKubeconfigFlags(cmd)

	return cmd
}

type Apply struct {
	FleetClient
	BundleInputArgs
	OutputArgsNoDefault
	Label                        map[string]string `usage:"Labels to apply to created bundles" short:"l"`
	TargetsFile                  string            `usage:"Addition source of targets and restrictions to be append"`
	Compress                     bool              `usage:"Force all resources to be compressed" short:"c"`
	ServiceAccount               string            `usage:"Service account to assign to bundle created" short:"a"`
	SyncGeneration               int               `usage:"Generation number used to force sync the deployment"`
	TargetNamespace              string            `usage:"Ensure this bundle goes to this target namespace"`
	Paused                       bool              `usage:"Create bundles in a paused state"`
	Commit                       string            `usage:"Commit to assign to the bundle" env:"COMMIT"`
	Username                     string            `usage:"Basic auth username for helm repo" env:"HELM_USERNAME"`
	PasswordFile                 string            `usage:"Path of file containing basic auth password for helm repo"`
	CACertsFile                  string            `usage:"Path of custom cacerts for helm repo" name:"cacerts-file"`
	SSHPrivateKeyFile            string            `usage:"Path of ssh-private-key for helm repo" name:"ssh-privatekey-file"`
	HelmRepoURLRegex             string            `usage:"Helm credentials will be used if the helm repo matches this regex. Credentials will not be used if this is empty or not provided" name:"helm-repo-url-regex"`
	KeepResources                bool              `usage:"Keep resources created after the GitRepo or Bundle is deleted" name:"keep-resources"`
	DeleteNamespace              bool              `usage:"Delete GitRepo target namespace after the GitRepo or Bundle is deleted" name:"delete-namespace"`
	HelmCredentialsByPathFile    string            `usage:"Path of file containing helm credentials for paths" name:"helm-credentials-by-path-file"`
	HelmBasicHTTP                bool              `usage:"Uses plain HTTP connections when downloading from helm repositories" name:"helm-basic-http"`
	HelmInsecureSkipTLS          bool              `usage:"Skip TLS verification when downloading from helm repositories" name:"helm-insecure-skip-tls"`
	CorrectDrift                 bool              `usage:"Rollback any change made from outside of Fleet" name:"correct-drift"`
	CorrectDriftForce            bool              `usage:"Use --force when correcting drift. Resources can be deleted and recreated" name:"correct-drift-force"`
	CorrectDriftKeepFailHistory  bool              `usage:"Keep helm history for failed rollbacks" name:"correct-drift-keep-fail-history"`
	OCIRegistrySecret            string            `usage:"OCI storage registry secret name" name:"oci-registry-secret"`
	DrivenScan                   bool              `usage:"Use driven scan. Bundles are defined by the user" name:"driven-scan"`
	DrivenScanSeparator          string            `usage:"Separator to use for bundle folder and options file" name:"driven-scan-sep" default:":"`
	BundleCreationMaxConcurrency int               `usage:"Maximum number of concurrent bundle creation routines" name:"bundle-creation-max-concurrency" default:"4" env:"FLEET_BUNDLE_CREATION_MAX_CONCURRENCY"`
	ImagescanEnabled             bool              `usage:"Enable imagescan. If disabled, found imagescans will lead to errors" name:"imagescan-enabled"`
	CheckoutRoot                 string            `usage:"Reject bundle directories and options files resolving outside this directory" name:"checkout-root"`
}

func (r *Apply) PersistentPre(_ *cobra.Command, _ []string) error {
	if err := r.SetupDebug(); err != nil {
		return fmt.Errorf("failed to set up debug logging: %w", err)
	}

	return nil
}

func (a *Apply) Run(cmd *cobra.Command, args []string) error {
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zopts)))

	// Apply retries on conflict errors.
	// We could have race conditions updating the Bundle in high load situations
	var err error
	retries, err := apply.GetOnConflictRetries()
	if err != nil {
		log.Log.Error(err, "failed parsing env variable, using defaults", "name", apply.FleetApplyConflictRetriesEnv)
	}
	for range retries {
		err = a.run(cmd, args)
		if !apierrors.IsConflict(err) {
			break
		}
	}

	return err
}

func (a *Apply) run(cmd *cobra.Command, args []string) error {
	labels := a.Label
	if a.Commit == "" {
		a.Commit = currentCommit(".")
	}
	if a.Commit != "" {
		if labels == nil {
			labels = map[string]string{}
		}
		labels[fleet.CommitLabel] = a.Commit
	}

	name := ""
	opts := apply.Options{
		Namespace:                    a.Namespace,
		BundleFile:                   a.BundleFile,
		Output:                       writer.NewDefaultNone(a.Output),
		Compress:                     a.Compress,
		ServiceAccount:               a.ServiceAccount,
		Labels:                       labels,
		TargetsFile:                  a.TargetsFile,
		TargetNamespace:              a.TargetNamespace,
		Paused:                       a.Paused,
		SyncGeneration:               int64(a.SyncGeneration),
		HelmRepoURLRegex:             a.HelmRepoURLRegex,
		KeepResources:                a.KeepResources,
		DeleteNamespace:              a.DeleteNamespace,
		CorrectDrift:                 a.CorrectDrift,
		CorrectDriftForce:            a.CorrectDriftForce,
		CorrectDriftKeepFailHistory:  a.CorrectDriftKeepFailHistory,
		DrivenScan:                   a.DrivenScan,
		DrivenScanSeparator:          a.DrivenScanSeparator,
		OCIRegistrySecret:            a.OCIRegistrySecret,
		BundleCreationMaxConcurrency: a.BundleCreationMaxConcurrency,
		ImagescanEnabled:             a.ImagescanEnabled,
		CheckoutRoot:                 a.CheckoutRoot,
	}

	if err := a.addAuthToOpts(&opts, os.ReadFile, a.HelmBasicHTTP, a.HelmInsecureSkipTLS); err != nil {
		return fmt.Errorf("adding auth to opts: %w", err)
	}

	switch {
	case a.File == "-":
		opts.BundleReader = os.Stdin
		if len(args) != 1 {
			return errors.New("the bundle name is required as the first argument")
		}
		name = args[0]
	case a.File != "":
		f, err := os.Open(a.File)
		if err != nil {
			return err
		}
		defer f.Close()
		opts.BundleReader = f
		if len(args) != 1 {
			return errors.New("the bundle name is required as the first argument")
		}
		name = args[0]
	case len(args) < 1:
		return errors.New("at least one argument is required: BUNDLE_NAME")
	default:
		name = args[0]
		args = args[1:]
	}

	ctx := log.IntoContext(cmd.Context(), ctrl.Log)

	// When an output is set the bundles are rendered locally and the cluster
	// is never contacted: CreateBundles and CreateBundlesDriven skip pruning
	// and writeBundle returns right after printing, so the client and the
	// recorder are left nil. Building a client here unconditionally made
	// `fleet apply --output` fail with an empty kubeconfig, even though it has
	// nothing to talk to a cluster about.
	//
	// The condition is on opts.Output, the very field the apply package
	// branches on, so this gate cannot drift from the one used there.
	var c client.Client
	var recorder record.EventRecorder
	if opts.Output == nil {
		cfg, err := getKubeconfig()
		if err != nil {
			return fmt.Errorf("%w (use --output to render bundles without a cluster)", err)
		}
		c, err = client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		recorder, err = getEventRecorder(cfg, "fleet-apply")
		if err != nil {
			return err
		}
	}

	if opts.DrivenScan {
		return apply.CreateBundlesDriven(ctx, c, recorder, name, args, opts)
	}
	return apply.CreateBundles(ctx, c, recorder, name, args, opts)
}

// addAuthToOpts adds auth if provided as arguments. It will look first for HelmCredentialsByPathFile. If HelmCredentialsByPathFile
// is not provided it means that the same helm secret should be used for all helm repositories, then it will look for
// Username, PasswordFile, CACertsFile and SSHPrivateKeyFile.
// It will also set the values for using basic HTTP connections and skipping TLS.
func (a *Apply) addAuthToOpts(opts *apply.Options, readFile readFile, helmBasicHTTP, helmInsecureSkipTLS bool) error {
	if a.HelmCredentialsByPathFile != "" {
		file, err := readFile(a.HelmCredentialsByPathFile)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		var authByPath map[string]bundlereader.Auth
		err = yaml.NewYAMLToJSONDecoder(bytes.NewBuffer(file)).Decode(&authByPath)
		if err != nil {
			return err
		}
		opts.AuthByPath = authByPath

		return nil
	}

	if a.Username != "" && a.PasswordFile != "" {
		password, err := readFile(a.PasswordFile)
		if err != nil && !os.IsNotExist(err) {
			return err
		}

		opts.Auth.Username = a.Username
		opts.Auth.Password = string(password)
	}
	if a.CACertsFile != "" {
		cabundle, err := readFile(a.CACertsFile)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		opts.Auth.CABundle = cabundle
	}
	if a.SSHPrivateKeyFile != "" {
		privateKey, err := readFile(a.SSHPrivateKeyFile)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		opts.Auth.SSHPrivateKey = privateKey
	}

	opts.Auth.BasicHTTP = helmBasicHTTP
	opts.Auth.InsecureSkipVerify = helmInsecureSkipTLS
	if raw := os.Getenv(ssh.KnownHostsEnvVar); raw != "" {
		opts.Auth.SSHKnownHosts = []byte(raw)
	}

	return nil
}

// currentCommit returns the HEAD commit SHA of the git repository
// containing dir, or "" if dir is not inside a git repository.
func currentCommit(dir string) string {
	repo, err := gogit.PlainOpenWithOptions(dir, &gogit.PlainOpenOptions{DetectDotGit: true})
	if err != nil {
		return ""
	}
	hash, err := repo.ResolveRevision(plumbing.Revision("HEAD"))
	if err != nil {
		return ""
	}
	return hash.String()
}

// writeTmpKnownHosts creates a temporary file and writes known_hosts data to it, if such data is available from
// environment variable `FLEET_KNOWN_HOSTS`.
// It returns the name of the file and any error which may have happened while creating the file or writing to it.
func getEventRecorder(config *rest.Config, componentName string) (record.EventRecorder, error) {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}

	broadcaster := record.NewBroadcaster()
	broadcaster.StartStructuredLogging(0)
	broadcaster.StartRecordingToSink(&typedv1core.EventSinkImpl{
		Interface: clientset.CoreV1().Events(""),
	})

	return broadcaster.NewRecorder(scheme, corev1.EventSource{Component: componentName}), nil
}
