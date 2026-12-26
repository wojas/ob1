package probe

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/wojas/ob1/internal/userstore"
	"github.com/wojas/ob1/internal/vaultstore"
)

const defaultIdle = 150 * time.Second

// NewCommand returns the command line of ob1-probe.
func NewCommand() *cobra.Command {
	return newCommand(defaultLimits, defaultPace)
}

func newCommand(limits limits, pace pace) *cobra.Command {
	root := &cobra.Command{
		Use:   "ob1-probe",
		Short: "Run one scripted pass against a sync server and record what it does",
		Long: `Run one scripted pass against the sync server of a test vault and record what it does.

The probe only works on a vault whose configured name is exactly "Test" (case matters),
and changes only paths that start with "ob1-probe-". Use "ob1 login" and "ob1 vault setup"
first. The script is described in spec/real-server-probe.md. "ob1-probe plan" prints the
steps and limits without connecting.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	var idle time.Duration
	planCommand := &cobra.Command{
		Use:   "plan",
		Short: "Print the steps and the limits, without connecting",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := io.WriteString(cmd.OutOrStdout(), plan(defaultIdle))
			return err
		},
	}

	var transcriptPath, reportPath string
	runCommand := &cobra.Command{
		Use:   "run <vault-dir> --transcript FILE --report FILE",
		Short: "Run all steps once",
		Long: `Run all steps once and write a transcript and a report.

The transcript has one JSON line per frame, without the token, the key hash and file
bodies. The report is Markdown; the same facts are written as JSON next to it, with the
extension .json instead of that of the report. None of these files may exist yet. They
contain decrypted paths and device names of the vault.

The run ends at the first error that a step does not ask for. It then exits with status 1
and lists the paths that probably still exist. It does not delete them; use
"ob1-probe cleanup" for that.`,
		Example: "  ob1-probe run ~/test-vault --transcript probe.jsonl --report probe.md",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if idle <= 0 || idle >= limits.Duration {
				return fmt.Errorf("--idle must be positive and less than %s", limits.Duration)
			}
			return runWithFiles(cmd, args[0], transcriptPath, reportPath, limits, pace, func(opts options) (*Report, error) {
				opts.Idle = idle
				return run(cmd.Context(), opts)
			})
		},
	}
	runCommand.Flags().StringVar(&transcriptPath, "transcript", "", "write the messages to this new file")
	runCommand.Flags().StringVar(&reportPath, "report", "", "write the report to this new file, and as JSON next to it")
	runCommand.Flags().DurationVar(&idle, "idle", defaultIdle, "how long A is silent in step 13")
	_ = runCommand.MarkFlagRequired("transcript")
	_ = runCommand.MarkFlagRequired("report")

	var folderTranscript, folderReport string
	folderCommand := &cobra.Command{
		Use:   "folder <vault-dir> --transcript FILE --report FILE",
		Short: "Find out what happens when a folder with a note in it is deleted",
		Long: fmt.Sprintf(`Find out what happens to a note when the folder that has it is deleted.

%s
Hard limits: %d connections, %d messages sent, %d KiB of file bodies uploaded, %s of run
time. Expected: %d connections, 6 to 8 messages, 1 KiB, and less than half a minute.

The vault must be called exactly %q, and only paths that start with %q are changed. A
refusal of the delete is a finding and does not end the run; every other error does.
The files are those of "ob1-probe run", and none of them may exist yet. After an aborted run,
use "ob1-probe cleanup".`, describe(folderSteps), folderLimits.Connections, folderLimits.Messages, folderLimits.UploadBytes>>10, folderLimits.Duration, folderLimits.Connections, VaultName, PathPrefix),
		Example: "  ob1-probe folder ~/test-vault --transcript folder.jsonl --report folder.md",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWithFiles(cmd, args[0], folderTranscript, folderReport, folderLimits, pace, func(opts options) (*Report, error) {
				return runFolder(cmd.Context(), opts)
			})
		},
	}
	folderCommand.Flags().StringVar(&folderTranscript, "transcript", "", "write the messages to this new file")
	folderCommand.Flags().StringVar(&folderReport, "report", "", "write the report to this new file, and as JSON next to it")
	_ = folderCommand.MarkFlagRequired("transcript")
	_ = folderCommand.MarkFlagRequired("report")

	var cleanupTranscript string
	cleanupCommand := &cobra.Command{
		Use:   "cleanup <vault-dir> --transcript FILE",
		Short: "Delete everything that probe runs left in the vault",
		Long: `Delete everything that probe runs left in the vault, over one connection.

That is every path that starts with "ob1-probe-", of all runs. Everything else stays. The
transcript file must not exist yet.`,
		Example: "  ob1-probe cleanup ~/test-vault --transcript cleanup.jsonl",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			opts, err := load(args[0], cmd, limits, pace)
			if err != nil {
				return err
			}
			files, err := createFiles(cleanupTranscript)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, files[0].Close()) }()
			opts.Transcript = files[0]
			deleted, err := cleanup(cmd.Context(), opts)
			for _, path := range deleted {
				fmt.Fprintln(cmd.OutOrStdout(), path)
			}
			return err
		},
	}
	cleanupCommand.Flags().StringVar(&cleanupTranscript, "transcript", "", "write the messages to this new file")
	_ = cleanupCommand.MarkFlagRequired("transcript")

	root.AddCommand(planCommand, runCommand, folderCommand, cleanupCommand)
	return root
}

// runWithFiles runs a script and writes its transcript and its report.
func runWithFiles(cmd *cobra.Command, dir string, transcriptPath string, reportPath string, limits limits, pace pace, run func(options) (*Report, error)) (err error) {
	jsonPath := strings.TrimSuffix(reportPath, filepath.Ext(reportPath)) + ".json"
	if jsonPath == reportPath {
		return errors.New("--report must not end in .json, that name is for the same facts as JSON")
	}
	opts, err := load(dir, cmd, limits, pace)
	if err != nil {
		return err
	}
	files, err := createFiles(transcriptPath, reportPath, jsonPath)
	if err != nil {
		return err
	}
	defer func() {
		for _, file := range files {
			err = errors.Join(err, file.Close())
		}
	}()

	opts.Transcript = files[0]
	report, runErr := run(opts)
	if report == nil {
		return runErr
	}
	body, err := report.json()
	if err == nil {
		_, err = files[2].Write(append(body, '\n'))
	}
	_, writeErr := io.WriteString(files[1], report.markdown())
	if len(report.Remaining) != 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "These paths probably still exist, use \"ob1-probe cleanup\" to delete them:")
		for _, path := range report.Remaining {
			fmt.Fprintln(cmd.ErrOrStderr(), "  "+path)
		}
	}
	return errors.Join(runErr, err, writeErr)
}

// load reads the vault configuration and the token, as the commands of ob1 do. It
// does not read the token for the wrong vault.
func load(dir string, cmd *cobra.Command, limits limits, pace pace) (options, error) {
	vault, err := vaultstore.NewInDir(dir).Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return options{}, errors.New("no vault config found there; run `ob1 vault setup <id>` in that folder first")
		}
		return options{}, err
	}
	if err := checkVaultName(vault.VaultName); err != nil {
		return options{}, err
	}
	store, err := userstore.NewDefault()
	if err != nil {
		return options{}, err
	}
	user, err := store.Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return options{}, errors.New("no local session found; run `ob1 login` first")
		}
		return options{}, err
	}
	return options{Vault: vault, Token: user.Token, Progress: cmd.ErrOrStderr(), Limits: limits, Pace: pace}, nil
}

// createFiles creates new files, or none if one of them exists.
func createFiles(paths ...string) ([]*os.File, error) {
	var files []*os.File
	for _, path := range paths {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			for _, file := range files {
				_ = file.Close()
				_ = os.Remove(file.Name())
			}
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}
