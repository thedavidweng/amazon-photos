package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/thedavidweng/amazon-photos/internal/config"
	"github.com/thedavidweng/amazon-photos/internal/model"
	"github.com/thedavidweng/amazon-photos/internal/output"
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

func newUsageCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "usage",
		Short: "Show Amazon Photos / Drive account storage usage",
		RunE: withClient("usage", func(ctx context.Context, cmd *cobra.Command, args []string, app *AppContext, r *output.Renderer, meta output.RuntimeMetaInput, client *aphotos.Client) error {
			usage, err := client.GetUsage(ctx)
			if err != nil {
				return r.FailError(meta, err)
			}
			return r.Render(meta, usage, nil, func() {
				r.Human("Last Calculated: %s", formatTime(usage.LastCalculated))
				r.Human("Photos:  %d items (%d bytes total, %d bytes billable)", usage.Photo.Total.Count, usage.Photo.Total.Bytes, usage.Photo.Billable.Bytes)
				r.Human("Videos:  %d items (%d bytes total, %d bytes billable)", usage.Video.Total.Count, usage.Video.Total.Bytes, usage.Video.Billable.Bytes)
				r.Human("Docs:    %d items (%d bytes total, %d bytes billable)", usage.Doc.Total.Count, usage.Doc.Total.Bytes, usage.Doc.Billable.Bytes)
				r.Human("Other:   %d items (%d bytes total, %d bytes billable)", usage.Other.Total.Count, usage.Other.Total.Bytes, usage.Other.Billable.Bytes)
			})
		}),
	}
}

type DoctorCheck struct {
	Grade   int    `json:"grade"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

type DoctorReport struct {
	Healthy      bool          `json:"healthy"`
	Unconfigured bool          `json:"unconfigured,omitempty"`
	Checks       []DoctorCheck `json:"checks"`
}

func newDoctorCmd() *cobra.Command {
	var writeProbe bool
	var confirm bool
	var allowUnconfigured bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run graded diagnostic checks on configuration, credentials, regional routing, and API connectivity",
		RunE: func(cmd *cobra.Command, args []string) error {
			app := GetAppContext(cmd.Context())
			r := newRenderer(app, cmd)
			meta := metaInput(app, "doctor")

			if writeProbe && !confirm {
				return r.FailError(meta, model.NewCommandError(model.ErrConfirmationRequired, "--write-probe creates and trashes a temporary remote folder; pass --confirm to proceed"))
			}

			ctx := cmd.Context()
			if app.Timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, app.Timeout)
				defer cancel()
			}

			report, failErr := runDoctorChecks(ctx, app, writeProbe, allowUnconfigured)
			if app.Region != "" {
				meta.Region = app.Region
			}

			if failErr != nil && !report.Healthy {
				if !r.JSON {
					renderDoctorHuman(r, report)
				}
				return r.FailWithData(meta, report, failErr, nil)
			}

			return r.Render(meta, report, nil, func() {
				renderDoctorHuman(r, report)
			})
		},
	}

	cmd.Flags().BoolVar(&writeProbe, "write-probe", false, "run opt-in remote folder create + trash probe")
	cmd.Flags().BoolVar(&confirm, "confirm", false, "confirm opt-in remote write probe")
	cmd.Flags().BoolVar(&allowUnconfigured, "allow-unconfigured", false, "succeed when no credentials are configured (CI safe)")
	return cmd
}

func renderDoctorHuman(r *output.Renderer, report DoctorReport) {
	for _, c := range report.Checks {
		r.Human("[%s] Grade %d (%s): %s", strings.ToUpper(c.Status), c.Grade, c.Name, c.Message)
		if c.Hint != "" {
			r.Human("  Hint: %s", c.Hint)
		}
	}
}

func runDoctorChecks(ctx context.Context, app *AppContext, writeProbe, allowUnconfigured bool) (DoctorReport, error) {
	var checks []DoctorCheck
	cfgPath := config.ResolveConfigPath(app.ConfigFile)

	configCheck, configErr := checkDoctorConfigPermissions(cfgPath)
	checks = append(checks, configCheck)
	if configErr != nil {
		return DoctorReport{Healthy: false, Checks: checks}, configErr
	}

	credChecks, client, unconfigured, credErr := checkDoctorCredentials(app, allowUnconfigured)
	checks = append(checks, credChecks...)
	if credErr != nil {
		return DoctorReport{Healthy: false, Unconfigured: unconfigured, Checks: checks}, credErr
	}
	if unconfigured {
		return DoctorReport{Healthy: true, Unconfigured: true, Checks: checks}, nil
	}
	defer func() { _ = client.Close() }()

	rootCheck, rootID, rootErr := checkDoctorRootAndUsage(ctx, client)
	checks = append(checks, rootCheck)
	if rootErr != nil {
		return DoctorReport{Healthy: false, Checks: checks}, rootErr
	}

	searchCheck, searchErr := checkDoctorSearchProbe(ctx, client)
	checks = append(checks, searchCheck)
	if searchErr != nil {
		return DoctorReport{Healthy: false, Checks: checks}, searchErr
	}

	writeCheck, writeErr := checkDoctorWriteProbe(ctx, client, rootID, writeProbe)
	checks = append(checks, writeCheck)
	if writeErr != nil {
		return DoctorReport{Healthy: false, Checks: checks}, writeErr
	}

	return DoctorReport{Healthy: true, Checks: checks}, nil
}

func failDoctorCheck(grade int, name string, err error, hint string) DoctorCheck {
	return DoctorCheck{
		Grade:   grade,
		Name:    name,
		Status:  "fail",
		OK:      false,
		Message: aphotos.Redact(err.Error()),
		Hint:    hint,
	}
}

func checkDoctorConfigPermissions(cfgPath string) (DoctorCheck, error) {
	_, statErr := os.Stat(cfgPath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return DoctorCheck{
				Grade:   1,
				Name:    "config_permissions",
				Status:  "skipped",
				OK:      true,
				Message: fmt.Sprintf("config file %s not present (checking env credentials)", cfgPath),
			}, nil
		}
		return failDoctorCheck(1, "config_permissions", statErr, ""), &aphotos.ConfigError{Field: "config_file", Message: statErr.Error(), Cause: statErr}
	}
	permOK, msg, hint := config.CheckConfigPermissions(cfgPath)
	status := "pass"
	if !permOK {
		status = "warn"
	}
	return DoctorCheck{
		Grade:   1,
		Name:    "config_permissions",
		Status:  status,
		OK:      permOK,
		Message: msg,
		Hint:    hint,
	}, nil
}

func checkDoctorCredentials(app *AppContext, allowUnconfigured bool) ([]DoctorCheck, *aphotos.Client, bool, error) {
	creds, credErr := config.LoadCredentials(app.ConfigFile, app.Profile, app.Region)
	if credErr != nil {
		isUnconfigured := strings.Contains(credErr.Error(), "no credentials configured") || strings.Contains(credErr.Error(), "not found")
		if isUnconfigured && allowUnconfigured {
			return []DoctorCheck{
				{Grade: 2, Name: "credentials_and_region", Status: "skipped", OK: true, Message: "unconfigured (allowed via --allow-unconfigured)"},
				{Grade: 3, Name: "account_root_and_usage", Status: "skipped", OK: true, Message: "skipped (unconfigured)"},
				{Grade: 4, Name: "search_read_probe", Status: "skipped", OK: true, Message: "skipped (unconfigured)"},
				{Grade: 5, Name: "write_probe", Status: "skipped", OK: true, Message: "skipped (unconfigured)"},
			}, nil, true, nil
		}
		return []DoctorCheck{failDoctorCheck(2, "credentials_and_region", credErr, "Run 'aphotos auth import <cookie-file> --region <region>' to configure credentials.")}, nil, isUnconfigured, mapCredentialInitError(credErr)
	}

	app.Region = string(creds.Region)
	client, clientErr := aphotos.NewClient(aphotos.Options{
		Region:       creds.Region,
		Cookies:      creds.Cookies,
		DriveURL:     creds.DriveURL,
		UploadURL:    creds.UploadURL,
		ThumbnailURL: creds.ThumbnailURL,
		HTTPClient:   app.HTTPClient,
		Transport:    app.Transport,
	})
	if clientErr != nil {
		return []DoctorCheck{failDoctorCheck(2, "credentials_and_region", clientErr, "")}, nil, false, clientErr
	}

	rc := client.RegionConfig()
	return []DoctorCheck{{
		Grade:   2,
		Name:    "credentials_and_region",
		Status:  "pass",
		OK:      true,
		Message: fmt.Sprintf("region %s (%s) resolved with %d required cookies", rc.Region, rc.Evidence, len(rc.RequiredCookies)),
	}}, client, false, nil
}

func checkDoctorRootAndUsage(ctx context.Context, client *aphotos.Client) (DoctorCheck, string, error) {
	root, rootErr := client.GetRoot(ctx)
	if rootErr != nil {
		return failDoctorCheck(3, "account_root_and_usage", rootErr, diagnosticHintForError(rootErr)), "", rootErr
	}
	usage, usageErr := client.GetUsage(ctx)
	if usageErr != nil {
		return failDoctorCheck(3, "account_root_and_usage", usageErr, diagnosticHintForError(usageErr)), "", usageErr
	}
	return DoctorCheck{
		Grade:   3,
		Name:    "account_root_and_usage",
		Status:  "pass",
		OK:      true,
		Message: fmt.Sprintf("root node %s (photos: %d, videos: %d)", root.ID, usage.Photo.Total.Count, usage.Video.Total.Count),
	}, root.ID, nil
}

func checkDoctorSearchProbe(ctx context.Context, client *aphotos.Client) (DoctorCheck, error) {
	searchPage, searchErr := client.Search(ctx, aphotos.SearchOptions{Limit: 1})
	if searchErr != nil {
		return failDoctorCheck(4, "search_read_probe", searchErr, diagnosticHintForError(searchErr)), searchErr
	}
	return DoctorCheck{
		Grade:   4,
		Name:    "search_read_probe",
		Status:  "pass",
		OK:      true,
		Message: fmt.Sprintf("search probe returned totalCount=%d", searchPage.TotalCount),
	}, nil
}

func checkDoctorWriteProbe(ctx context.Context, client *aphotos.Client, rootID string, writeProbe bool) (DoctorCheck, error) {
	if !writeProbe {
		return DoctorCheck{
			Grade:   5,
			Name:    "write_probe",
			Status:  "skipped",
			OK:      true,
			Message: "write probe skipped (pass --write-probe --confirm to test remote folder creation and trash)",
		}, nil
	}

	probeName := fmt.Sprintf(".aphotos-doctor-probe-%d", time.Now().UTC().Unix())
	created, createErr := client.CreateFolder(ctx, probeName, rootID)
	if createErr != nil {
		return failDoctorCheck(5, "write_probe", createErr, diagnosticHintForError(createErr)), createErr
	}
	if trashErr := client.MoveToTrash(ctx, []string{created.ID}); trashErr != nil {
		return failDoctorCheck(5, "write_probe", trashErr, diagnosticHintForError(trashErr)), trashErr
	}
	return DoctorCheck{
		Grade:   5,
		Name:    "write_probe",
		Status:  "pass",
		OK:      true,
		Message: fmt.Sprintf("created and trashed probe folder %s", created.ID),
	}, nil
}

func diagnosticHintForError(err error) string {
	if _, ok := errors.AsType[*aphotos.AuthenticationError](err); ok {
		return "Session cookies were rejected (HTTP 401). Export fresh cookies from an active browser session and run 'aphotos auth import <cookie-file>'."
	}
	if _, ok := errors.AsType[*aphotos.PermissionError](err); ok {
		return "Access denied (HTTP 403). Verify that your account has access to the configured Amazon marketplace region."
	}
	if _, ok := errors.AsType[*aphotos.RateLimitError](err); ok {
		return "Rate limited by Amazon Photos (HTTP 429). Wait for the Retry-After window and reduce concurrent requests."
	}
	if _, ok := errors.AsType[*aphotos.RemoteProtocolError](err); ok {
		return "Unexpected response shape from the unofficial Amazon Photos Web API; the remote endpoint contract may have changed."
	}
	return ""
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
