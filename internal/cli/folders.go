package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/thedavidweng/amazon-photos/internal/output"
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

func newFoldersCmd() *cobra.Command {
	foldersCmd := &cobra.Command{
		Use:   "folders",
		Short: "Manage Amazon Drive / Photos folders",
	}

	var parentID string
	var listLimit, listOffset int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List folders",
		RunE: withClient("folders list", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			items, count, err := client.ListFolders(ctx, parentID, listLimit, listOffset)
			if err != nil {
				return r.FailError(meta, err)
			}
			data := newNodeListResult(items, count, listOffset, listLimit)
			return r.Render(meta, data, nil, func() {
				r.Human("Folders: %d total (showing %d)", count, len(data.Items))
				for i := range data.Items {
					f := &data.Items[i]
					r.Human("%s\t%s\tCreatedDate=%s", f.ID, f.Name, formatTime(f.CreatedDate))
				}
			})
		}),
	}
	listCmd.Flags().StringVar(&parentID, "parent", "", "parent folder node ID")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "page size (1-200)")
	listCmd.Flags().IntVar(&listOffset, "offset", 0, "starting pagination offset")

	var createParentID string
	createCmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a folder (defaults to account root when --parent is omitted)",
		Args:  requireExactArgs("folders create", 1, "folder <name> is required"),
		RunE: withClient("folders create", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			folder, err := client.CreateFolder(ctx, args[0], createParentID)
			if err != nil {
				return r.FailError(meta, err)
			}
			return r.Render(meta, folder, nil, func() {
				r.Human("Created folder %s (%s)", folder.ID, folder.Name)
			})
		}),
	}
	createCmd.Flags().StringVar(&createParentID, "parent", "", "parent folder node ID (defaults to root)")

	foldersCmd.AddCommand(listCmd, createCmd)
	return foldersCmd
}
