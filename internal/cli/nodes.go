package cli

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/thedavidweng/amazon-photos/internal/model"
	"github.com/thedavidweng/amazon-photos/internal/output"
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

type NodeListResult struct {
	Items      []aphotos.Node `json:"items"`
	TotalCount int            `json:"totalCount"`
	Offset     int            `json:"offset"`
	Limit      int            `json:"limit"`
}

func newNodeListResult(items []aphotos.Node, totalCount, offset, limit int) NodeListResult {
	if items == nil {
		items = []aphotos.Node{}
	}
	return NodeListResult{
		Items:      items,
		TotalCount: totalCount,
		Offset:     offset,
		Limit:      limit,
	}
}

func newNodeSettingCmd(name, short, undoDesc, field string, set func(ctx context.Context, client *aphotos.Client, nodeIDs []string, value bool) ([]aphotos.Node, error)) *cobra.Command {
	var undo bool
	cmd := &cobra.Command{
		Use:   name + " <node-id...>",
		Short: short,
		Args:  requireMinArgs(name, 1, "at least one <node-id> is required"),
		RunE: withClient(name, func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			updated, err := set(ctx, client, args, !undo)
			if err != nil {
				if len(updated) > 0 {
					return r.PartialFailure(meta, updated, err, nil)
				}
				return r.FailError(meta, err)
			}
			return r.Render(meta, updated, nil, func() {
				r.Human("Updated %s=%t on %d node(s)", field, !undo, len(updated))
			})
		}),
	}
	cmd.Flags().BoolVar(&undo, "undo", false, undoDesc)
	return cmd
}

func newFavoriteCmd() *cobra.Command {
	return newNodeSettingCmd(
		"favorite",
		"Mark node(s) as favorite (or remove favorite with --undo)",
		"unset favorite status",
		"favorite",
		func(ctx context.Context, client *aphotos.Client, nodeIDs []string, value bool) ([]aphotos.Node, error) {
			return client.SetFavorite(ctx, nodeIDs, value)
		},
	)
}

func newHideCmd() *cobra.Command {
	return newNodeSettingCmd(
		"hide",
		"Mark node(s) as hidden (or unhide with --undo)",
		"unset hidden status",
		"hidden",
		func(ctx context.Context, client *aphotos.Client, nodeIDs []string, value bool) ([]aphotos.Node, error) {
			return client.SetHidden(ctx, nodeIDs, value)
		},
	)
}

func requireMinArgs(command string, minCount int, msg string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < minCount {
			app := GetAppContext(cmd.Context())
			r := newRenderer(app, cmd)
			return r.FailError(metaInput(app, command), model.NewCommandError(model.ErrValidationFailed, msg))
		}
		for _, a := range args {
			if strings.TrimSpace(a) == "" {
				app := GetAppContext(cmd.Context())
				r := newRenderer(app, cmd)
				return r.FailError(metaInput(app, command), model.NewCommandError(model.ErrValidationFailed, "argument must not be empty"))
			}
		}
		return nil
	}
}

func requireExactArgs(command string, count int, msg string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != count {
			app := GetAppContext(cmd.Context())
			r := newRenderer(app, cmd)
			return r.FailError(metaInput(app, command), model.NewCommandError(model.ErrValidationFailed, msg))
		}
		return nil
	}
}

func init() {
	registerSubcommand(newAlbumsCmd)
	registerSubcommand(newFoldersCmd)
	registerSubcommand(newTrashCmd)
	registerSubcommand(newFavoriteCmd)
	registerSubcommand(newHideCmd)
}
