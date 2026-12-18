package abicli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/google/go-github/v93/github"
)

var errUsage = errors.New("invalid arguments (see abi-cli --help)")

func Run(ctx context.Context, args []string, log io.Writer) error {
	return run(ctx, args, log, nil)
}

func run(ctx context.Context, args []string, log io.Writer, gh *github.Client) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(log, "Usage: abi-cli <init|submit|finalize|gitlab> [options]")
		return nil
	}
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "gitlab":
		return dispatchGitLab(ctx, args[1:], log)
	case "init":
		return initialize(ctx, args[1:], log, gh)
	case "submit":
		return submit(ctx, args[1:], log)
	case "finalize":
		return finalize(ctx, args[1:], log)
	default:
		return errUsage
	}
}

func finalize(ctx context.Context, args []string, log io.Writer) error {
	flags := flag.NewFlagSet("abi-cli finalize", flag.ContinueOnError)
	flags.SetOutput(log)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errUsage
	}
	payload, err := readEvent()
	if err != nil {
		return err
	}
	target, reason, err := payload.closure(os.Getenv("GITHUB_EVENT_NAME"))
	if err != nil {
		return err
	}
	client, err := newAPI(log)
	if err != nil {
		return err
	}
	return client.finalize(ctx, target, reason)
}
