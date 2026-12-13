package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/thedavidweng/amazon-photos/internal/output"
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

type AlbumMembersMutationResult struct {
	AlbumID   string   `json:"albumId"`
	Operation string   `json:"operation"`
	NodeIDs   []string `json:"nodeIds"`
}

func newAlbumsCmd() *cobra.Command {
	albumsCmd := &cobra.Command{
		Use:   "albums",
		Short: "Manage Amazon Photos albums (visual collections)",
	}

	var listLimit, listOffset int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List albums",
		RunE: withClient("albums list", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			items, count, err := client.ListAlbums(ctx, listLimit, listOffset)
			if err != nil {
				return r.FailError(meta, err)
			}
			data := newNodeListResult(items, count, listOffset, listLimit)
			return r.Render(meta, data, nil, func() {
				r.Human("Albums: %d total (showing %d)", count, len(data.Items))
				for i := range data.Items {
					a := &data.Items[i]
					r.Human("%s\t%s\tCreatedDate=%s", a.ID, a.Name, formatTime(a.CreatedDate))
				}
			})
		}),
	}
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "page size (1-200)")
	listCmd.Flags().IntVar(&listOffset, "offset", 0, "starting pagination offset")

	createCmd := &cobra.Command{
		Use:   "create <name> [node-id...]",
		Short: "Create a new album and optionally add initial media node IDs",
		Args:  requireMinArgs("albums create", 1, "album <name> is required"),
		RunE: withClient("albums create", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			album, err := client.CreateAlbum(ctx, args[0], args[1:]...)
			if err != nil {
				if album != nil {
					return r.PartialFailure(meta, album, err, nil)
				}
				return r.FailError(meta, err)
			}
			return r.Render(meta, album, nil, func() {
				r.Human("Created album %s (%s)", album.ID, album.Name)
			})
		}),
	}

	addCmd := newAlbumMembersCmd("add", "Add media nodes to an album", "Added %d node(s) to album %s", func(client *aphotos.Client, ctx context.Context, albumID string, nodeIDs []string) error {
		return client.AddAlbumMembers(ctx, albumID, nodeIDs)
	})
	removeCmd := newAlbumMembersCmd("remove", "Remove media nodes from an album", "Removed %d node(s) from album %s", func(client *aphotos.Client, ctx context.Context, albumID string, nodeIDs []string) error {
		return client.RemoveAlbumMembers(ctx, albumID, nodeIDs)
	})

	renameCmd := &cobra.Command{
		Use:   "rename <album-id> <new-name>",
		Short: "Rename an album",
		Args:  requireExactArgs("albums rename", 2, "<album-id> and <new-name> are required"),
		RunE: withClient("albums rename", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			updated, err := client.RenameNode(ctx, args[0], args[1])
			if err != nil {
				return r.FailError(meta, err)
			}
			return r.Render(meta, updated, nil, func() {
				r.Human("Renamed album %s to %s", updated.ID, updated.Name)
			})
		}),
	}

	albumsCmd.AddCommand(listCmd, createCmd, addCmd, removeCmd, renameCmd)
	return albumsCmd
}

func newAlbumMembersCmd(operation, short, humanFormat string, mutate func(client *aphotos.Client, ctx context.Context, albumID string, nodeIDs []string) error) *cobra.Command {
	return &cobra.Command{
		Use:   operation + " <album-id> <node-id...>",
		Short: short,
		Args:  requireMinArgs("albums "+operation, 2, "<album-id> and at least one <node-id> are required"),
		RunE: withClient("albums "+operation, func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			if err := mutate(client, ctx, args[0], args[1:]); err != nil {
				return r.FailError(meta, err)
			}
			data := AlbumMembersMutationResult{
				AlbumID:   args[0],
				Operation: operation,
				NodeIDs:   args[1:],
			}
			return r.Render(meta, data, nil, func() {
				r.Human(humanFormat, len(args[1:]), args[0])
			})
		}),
	}
}
