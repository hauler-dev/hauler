package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"helm.sh/helm/v4/pkg/action"

	"hauler.dev/go/hauler/v2/cmd/hauler/cli/store"
	"hauler.dev/go/hauler/v2/internal/flags"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/log"
)

func addStore(parent *cobra.Command, ro *flags.CliRootOpts) {
	rso := &flags.StoreRootOpts{}

	cmd := &cobra.Command{
		Use:     "store",
		Aliases: []string{"s"},
		Short:   "Interact with the content store",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	rso.AddFlags(cmd)

	cmd.AddCommand(
		addStoreSync(rso, ro),
		addStoreExtract(rso, ro),
		addStoreLoad(rso, ro),
		addStoreSave(rso, ro),
		addStoreServe(rso, ro),
		addStoreInfo(rso, ro),
		addStoreCopy(rso, ro),
		addStoreAdd(rso, ro),
		addStoreRemove(rso, ro),
		addStoreCreate(rso, ro),
	)

	parent.AddCommand(cmd)
}

func addStoreExtract(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.ExtractOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:     "extract",
		Short:   "Extract artifacts from the content store to disk",
		Aliases: []string{"x"},
		Example: `  # extract a file
  hauler store extract hauler/install.sh:latest

  # extract an image as a docker load compatible tar
  hauler store extract ghcr.io/hauler-dev/library/busybox:stable

  # extract an image for a specific platform to a directory
  hauler store extract ghcr.io/hauler-dev/library/busybox:stable --platform linux/arm64 --output images`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.ExtractCmd(ctx, o, s, args[0], ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreSync(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.SyncOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync content to the content store",
		Args:  cobra.ExactArgs(0),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			// Check for ca-file & insecure-skip-tls-verify env variables
			if o.CaFile == "" {
				o.CaFile = os.Getenv(consts.CaFile)
			}

			// record which precedence-carrying flags the user explicitly set, so
			// the resolvers can let an explicit CLI value win over per-item/annotation
			o.TlogChanged = cmd.Flags().Changed("use-tlog-verify")
			o.ExcludeExtrasChanged = cmd.Flags().Changed("exclude-extras")
			o.InsecureChanged = cmd.Flags().Changed("insecure-skip-tls-verify")
			o.StoreChanged = cmd.Flags().Changed("store")
			o.RetriesChanged = cmd.Flags().Changed("retries")

			// env var only applies when the flag wasn't set, so an explicit --insecure-skip-tls-verify=false still wins
			if !o.InsecureChanged && os.Getenv(consts.InsecureSkipTLSVerify) == "true" {
				o.InsecureSkipTLSVerify = true
			}

			// --dry-run requires --products
			if o.DryRun && len(o.Products) == 0 {
				return fmt.Errorf("--dry-run requires --products")
			}
			// suppress log output during dry-run so YAML is the only stdout content
			// must be set before any log calls to keep stdout clean for piping
			if o.DryRun {
				log.FromContext(cmd.Context()).SetLevel("fatal")
			}
			// warn if products or product-registry flag is used by the user
			if cmd.Flags().Changed("products") {
				log.FromContext(cmd.Context()).Warnf("!!! WARNING !!! [--products] will be updating its default registry in a future release.")
			}
			if cmd.Flags().Changed("product-registry") {
				log.FromContext(cmd.Context()).Warnf("!!! WARNING !!! [--product-registry] will be updating its default registry in a future release.")
			}
			// check if the products flag was passed
			if len(o.Products) > 0 {
				// only clear the default if the user did not explicitly set it
				if !cmd.Flags().Changed("filename") {
					o.FileName = []string{}
				}
			}

			n, err := flags.ResolveConcurrency(cmd.Flags().Changed("concurrency"), o.Concurrency)
			if err != nil {
				return err
			}
			o.Concurrency = n

			// Must not be an unconditional assignment: rso.BlobConcurrency
			// may already hold an explicit --blob-concurrency value, which
			// has to win over anything derived from --concurrency.
			bc, err := flags.SyncBlobConcurrency(rso.BlobConcurrency, n)
			if err != nil {
				return err
			}
			rso.BlobConcurrency = bc

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			if o.DryRun {
				return store.SyncCmd(ctx, o, nil, rso, ro)
			}

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.SyncCmd(ctx, o, s, rso, ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreLoad(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.LoadOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "load",
		Short: "Load a content store from a store archive",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.LoadCmd(ctx, o, s, rso, ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreServe(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the content store via an OCI Compliant Registry, Fileserver, or Git Server",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		addStoreServeRegistry(rso, ro),
		addStoreServeFiles(rso, ro),
		addStoreServeGit(rso, ro),
	)

	return cmd
}

func addStoreServeRegistry(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.ServeRegistryOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "registry",
		Short: "Serve the OCI Compliant Registry",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.ServeRegistryCmd(ctx, o, s, rso, ro)
		},
	}

	o.AddFlags(cmd)

	return cmd
}

func addStoreServeFiles(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.ServeFilesOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "fileserver",
		Short: "Serve the Fileserver",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.ServeFilesCmd(ctx, o, s, ro)
		},
	}

	o.AddFlags(cmd)

	return cmd
}

func addStoreServeGit(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.ServeGitOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "git",
		Short: "(EXPERIMENTAL) Serve the Git Server",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.ServeGitCmd(ctx, o, s, ro)
		},
	}

	o.AddFlags(cmd)

	return cmd
}

func addStoreSave(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.SaveOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "save",
		Short: "Save a content store to a store archive",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.SaveCmd(ctx, o, s, rso, ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreInfo(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.InfoOpts{StoreRootOpts: rso}

	allowedValues := consts.ContentTypeFilters

	cmd := &cobra.Command{
		Use:     "info",
		Short:   "Print out information about the store",
		Args:    cobra.ExactArgs(0),
		Aliases: []string{"i", "list", "ls"},
		PreRunE: func(cmd *cobra.Command, args []string) error {
			// suppress log output specifically for the --check + json combination so
			// stdout stays pure, parseable JSON (--check emits progress/debug logs) --
			// must be set before any log calls to keep stdout clean for piping, matching
			// the `sync --dry-run` precedent. InfoCmd never logs anything on the success
			// path when --check is off, so suppression is unnecessary (and would be a
			// regression, silently swallowing e.g. ERR logs) for plain `-o json`.
			if o.Check && o.OutputFormat == "json" {
				log.FromContext(cmd.Context()).SetLevel("fatal")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			for _, allowed := range allowedValues {
				if o.TypeFilter == allowed {
					return store.InfoCmd(ctx, o, s)
				}
			}
			return fmt.Errorf("type must be one of %v", allowedValues)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreCopy(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.CopyOpts{StoreRootOpts: rso}

	allowedValues := consts.ContentTypeFilters

	cmd := &cobra.Command{
		Use:   "copy",
		Short: "Copy all store content to another location",
		Example: `  # supported copy target prefixes
  registry://  | reg:// | oci:// - Pushes the store to an OCI registry
  directory:// | dir://          - Extracts files and charts to a directory (--type image writes images as an OCI layout)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			for _, allowed := range allowedValues {
				if o.TypeFilter == allowed {
					return store.CopyCmd(ctx, o, s, args[0], ro)
				}
			}
			return fmt.Errorf("type must be one of %v", allowedValues)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreAdd(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add content to the store",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(
		addStoreAddFile(rso, ro),
		addStoreAddImage(rso, ro),
		addStoreAddChart(rso, ro),
		addStoreAddDirectory(rso, ro),
		addStoreAddGit(rso, ro),
	)

	return cmd
}

func addStoreAddFile(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.AddFileOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "file",
		Short: "Add a file to the store",
		Example: `  # fetch local file
  hauler store add file file.txt

  # fetch remote file
  hauler store add file https://get.rke2.io/install.sh

  # fetch remote file and assign new name
  hauler store add file https://get.hauler.dev --name hauler-install.sh`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.AddFileCmd(ctx, o, s, args[0], ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreAddDirectory(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.AddDirectoryOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "directory",
		Short: "(EXPERIMENTAL) Add a directory to the store",
		Example: `  # add a local directory
  hauler store add directory ./mydir

  # add a local directory and assign a new name
  hauler store add directory ./mydir --name mydir-v2`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.AddDirectoryCmd(ctx, o, s, args[0], ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreAddGit(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.AddGitOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "git",
		Short: "(EXPERIMENTAL) Add a git repository to the store",
		Example: `  # add an existing local bare repo
  hauler store add git myrepo.git

  # clone and add a remote repo in one step
  hauler store add git https://github.com/example/myrepo.git

  # clone a private repo using a username/access token
  hauler store add git https://github.com/example/myrepo.git --username me --password $TOKEN

  # clone over SSH
  hauler store add git git@github.com:example/myrepo.git --ssh-key ~/.ssh/id_ed25519`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.AddGitCmd(ctx, o, s, args[0], ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreAddImage(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.AddImageOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "image",
		Short: "Add a image to the store",
		Example: `  # fetch image
  hauler store add image busybox

  # fetch image with repository and tag
  hauler store add image library/busybox:stable

  # fetch image with full image reference and specific platform
  hauler store add image ghcr.io/hauler-dev/hauler-debug:v1.2.0 --platform linux/amd64

  # fetch image with full image reference via digest
  hauler store add image gcr.io/distroless/base@sha256:7fa7445dfbebae4f4b7ab0e6ef99276e96075ae42584af6286ba080750d6dfe5

  # fetch image with full image reference, specific platform, and signature verification
  curl -sfOL https://raw.githubusercontent.com/rancherfederal/carbide-releases/main/carbide-key.pub
  hauler store add image rgcrprod.azurecr.us/rancher/rke2-runtime:v1.31.5-rke2r1 --platform linux/amd64 --key carbide-key.pub

  # fetch image and rewrite path
  hauler store add image busybox --rewrite custom-path/busybox:latest

  # add image from local Docker daemon
  hauler store add image my-local-app:latest --local`,
		Args: cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			// Check for ca-file & insecure-skip-tls-verify env variables
			if o.CaFile == "" {
				o.CaFile = os.Getenv(consts.CaFile)
			}
			// env var only applies when the flag wasn't set, so an explicit --insecure-skip-tls-verify=false still wins
			if !cmd.Flags().Changed("insecure-skip-tls-verify") && os.Getenv(consts.InsecureSkipTLSVerify) == "true" {
				o.InsecureSkipTLSVerify = true
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.AddImageCmd(ctx, o, s, args[0], rso, ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreAddChart(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.AddChartOpts{StoreRootOpts: rso, ChartOpts: &action.ChartPathOptions{}}

	cmd := &cobra.Command{
		Use:   "chart",
		Short: "Add a helm chart to the store",
		Example: `  # fetch local helm chart
  hauler store add chart path/to/chart/directory --repo .

  # fetch local compressed helm chart
  hauler store add chart path/to/chart.tar.gz --repo .

  # fetch remote oci helm chart
  hauler store add chart hauler-helm --repo oci://ghcr.io/hauler-dev

  # fetch remote oci helm chart with version
  hauler store add chart hauler-helm --repo oci://ghcr.io/hauler-dev --version 1.2.0

  # fetch remote helm chart
  hauler store add chart rancher --repo https://releases.rancher.com/server-charts/stable

  # fetch remote helm chart with specific version
  hauler store add chart rancher --repo https://releases.rancher.com/server-charts/latest --version 2.10.1

  # fetch remote helm chart and rewrite path
  hauler store add chart hauler-helm --repo oci://ghcr.io/hauler-dev --rewrite custom-path/hauler-chart:latest`,
		Args: cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			n, err := flags.ResolveConcurrency(cmd.Flags().Changed("concurrency"), o.Concurrency)
			if err != nil {
				return err
			}
			o.Concurrency = n

			// Must not be an unconditional assignment: rso.BlobConcurrency
			// may already hold an explicit --blob-concurrency value, which
			// has to win over anything derived from --concurrency.
			bc, err := flags.SyncBlobConcurrency(rso.BlobConcurrency, n)
			if err != nil {
				return err
			}
			rso.BlobConcurrency = bc

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.AddChartCmd(ctx, o, s, args[0], rso, ro)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreCreate(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create content derived from the store",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(
		addStoreCreateManifest(rso, ro),
	)

	return cmd
}

func addStoreCreateManifest(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.CreateManifestOpts{StoreRootOpts: rso}

	cmd := &cobra.Command{
		Use:   "manifest",
		Short: "(EXPERIMENTAL) Create a hauler content manifest from the store's metadata",
		Example: `  # print a manifest for the default store to stdout
	hauler store create manifest

	# print a manifest for a specific store to stdout
	hauler store create manifest --store /path/to/my-store

	# write a manifest for a specific store to a file
	hauler store create manifest --store /path/to/store --output my-manifest.yaml`,
		Args: cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := o.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.CreateManifestCmd(ctx, o, s)
		},
	}
	o.AddFlags(cmd)

	return cmd
}

func addStoreRemove(rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *cobra.Command {
	o := &flags.RemoveOpts{}
	cmd := &cobra.Command{
		Use:   "remove <artifact-ref>",
		Short: "Remove an artifact from the content store",
		Example: `  # remove an image using full store reference
  hauler store info
  hauler store remove index.docker.io/library/busybox:stable

  # remove a chart using full store reference
  hauler store info
  hauler store remove hauler/rancher:2.8.4

  # remove a file using full store reference
  hauler store info
  hauler store remove hauler/rke2-install.sh

  # remove any artifact with the latest tag
  hauler store remove :latest

  # remove any artifact with 'busybox' in the reference
  hauler store remove busybox

  # force remove without verification
  hauler store remove busybox:latest --force`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			s, err := rso.Store(ctx, ro)
			if err != nil {
				return err
			}

			return store.RemoveCmd(ctx, o, s, args[0], ro, rso)
		},
	}
	o.AddFlags(cmd)

	return cmd
}
