package flags

import "github.com/spf13/cobra"

type ExtractOpts struct {
	*StoreRootOpts
	DestinationDir string
	Platform       string
	Force          bool // skip extract confirmation
}

func (o *ExtractOpts) AddFlags(cmd *cobra.Command) {
	f := cmd.Flags()

	f.StringVarP(&o.DestinationDir, "output", "o", "", "(Optional) Set the directory to output (defaults to current directory)")
	f.StringVarP(&o.Platform, "platform", "p", "", "(EXPERIMENTAL) (Optional) Specify the platform written to an image tar... i.e. linux/amd64 (defaults to linux/<host arch> for multi-platform images... one platform per tar)")
	f.BoolVarP(&o.Force, "force", "f", false, "(Optional) Extract artifact(s) without confirmation")
}
