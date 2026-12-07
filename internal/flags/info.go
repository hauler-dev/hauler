package flags

import "github.com/spf13/cobra"

type InfoOpts struct {
	*StoreRootOpts

	OutputFormat string
	TypeFilter   string
	SizeUnit     string
	ListRepos    bool
	ShowDigests  bool
	Check        bool
}

func (o *InfoOpts) AddFlags(cmd *cobra.Command) {
	f := cmd.Flags()

	f.StringVarP(&o.OutputFormat, "output", "o", "table", "(Optional) Specify the output format (table | json)")
	f.StringVar(&o.TypeFilter, "type", "all", "(Optional) Filter on content type (image | chart | file | rpm | deb | directory | git | sigs | atts | sbom | referrer)... file also matches rpm and deb")
	f.BoolVar(&o.ListRepos, "list-repos", false, "(Optional) List all repository names")
	f.BoolVar(&o.ShowDigests, "digests", false, "(Optional) Show digests of each artifact in the output table")
	f.BoolVar(&o.Check, "check", false,
		"(Optional) Check the integrity of each artifact by hashing every blob (slow on large stores)")
}
