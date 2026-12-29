package cli

import (
	"encoding/json"
	"fmt"

	"github.com/mistakenot/auto-shared/update"
	"github.com/spf13/cobra"
)

func newUpdateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Install the latest auto release",
		Long: `Install the latest release of the whole auto binary, not only auto watch. Same
as "auto update". An active user service is restarted on the new version; for a
service installed with --system it prints the command to run.`,
		Example: `  auto watch update`,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := update.Run(cmd.OutOrStdout(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			data, err := json.Marshal(result)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}
}
