package cli

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/thedavidweng/amazon-photos/internal/model"
	"github.com/thedavidweng/amazon-photos/internal/output"
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

type TrashMutationResult struct {
	Operation string   `json:"operation"`
	NodeIDs   []string `json:"nodeIds"`
}

func newTrashCmd() *cobra.Command {
	trashCmd := &cobra.Command{
		Use:   "trash",
		Short: "List, move to trash, or restore nodes from trash (no permanent purge in v1)",
	}

	var listLimit, listOffset int
	var listFilter, listSort string
	var listAll bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List trashed nodes",
		RunE: withClient("trash list", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			if listAll {
				items, err := client.ListAllTrash(ctx)
				data := newNodeListResult(items, len(items), 0, len(items))
				if err != nil {
					return r.PartialFailure(meta, data, err, nil)
				}
				return r.Render(meta, data, nil, func() {
					r.Human("Trash: %d items", len(data.Items))
					for i := range data.Items {
						n := &data.Items[i]
						r.Human("%s\t%s\t%s", n.ID, n.Kind, n.Name)
					}
				})
			}

			items, count, err := client.ListTrash(ctx, aphotos.TrashListOptions{
				Limit:  listLimit,
				Offset: listOffset,
				Sort:   listSort,
				Filter: listFilter,
			})
			if err != nil {
				return r.FailError(meta, err)
			}
			data := newNodeListResult(items, count, listOffset, listLimit)
			return r.Render(meta, data, nil, func() {
				r.Human("Trash: %d total (showing %d)", count, len(data.Items))
				for i := range data.Items {
					n := &data.Items[i]
					r.Human("%s\t%s\t%s", n.ID, n.Kind, n.Name)
				}
			})
		}),
	}
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "page size (1-200)")
	listCmd.Flags().IntVar(&listOffset, "offset", 0, "starting pagination offset")
	listCmd.Flags().StringVar(&listFilter, "filter", "", "raw filter override")
	listCmd.Flags().StringVar(&listSort, "sort", "", "sort order override")
	listCmd.Flags().BoolVar(&listAll, "all", false, "paginate through all trashed nodes (up to 9999 limit)")

	var confirmAdd bool
	addCmd := &cobra.Command{
		Use:   "add <node-id...>",
		Short: "Move node(s) to trash (requires --confirm)",
		Args:  requireMinArgs("trash add", 1, "at least one <node-id> is required"),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := GetAppContext(cmd.Context())
			if !confirmAdd && !promptConfirmTrashAdd(cmd, app, len(args)) {
				r := newRenderer(app, cmd)
				return r.FailError(metaInput(app, "trash add"), model.NewCommandError(model.ErrConfirmationRequired, "moving nodes to trash requires --confirm"))
			}
			return withClient("trash add", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
				if err := client.MoveToTrash(ctx, args); err != nil {
					return r.FailError(meta, err)
				}
				data := TrashMutationResult{
					Operation: "add",
					NodeIDs:   args,
				}
				return r.Render(meta, data, nil, func() {
					r.Human("Moved %d node(s) to trash", len(args))
				})
			})(cmd, args)
		},
	}
	addCmd.Flags().BoolVar(&confirmAdd, "confirm", false, "confirm moving node(s) to trash")

	restoreCmd := &cobra.Command{
		Use:   "restore <node-id...>",
		Short: "Restore node(s) from trash",
		Args:  requireMinArgs("trash restore", 1, "at least one <node-id> is required"),
		RunE: withClient("trash restore", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			if err := client.RestoreFromTrash(ctx, args); err != nil {
				return r.FailError(meta, err)
			}
			data := TrashMutationResult{
				Operation: "restore",
				NodeIDs:   args,
			}
			return r.Render(meta, data, nil, func() {
				r.Human("Restored %d node(s) from trash", len(args))
			})
		}),
	}

	trashCmd.AddCommand(listCmd, addCmd, restoreCmd)
	return trashCmd
}

func promptConfirmTrashAdd(cmd *cobra.Command, app *AppContext, count int) bool {
	if app == nil || app.JSON {
		return false
	}
	in := app.PromptIn
	if in == nil {
		fi, err := os.Stdin.Stat()
		if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
			return false
		}
		in = os.Stdin
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Move %d node(s) to trash? [y/N]: ", count)
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return ans == "y" || ans == "yes"
}
