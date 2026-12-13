package aperiodic

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type streamFlags struct {
	exchange string
	interval string
	symbols  string
	count    int
	duration time.Duration
	since    string
	replay   bool
}

func newStreamFlagSet() (*flag.FlagSet, *streamFlags) {
	f := &streamFlags{}
	fs := flag.NewFlagSet("aperiodic stream", flag.ContinueOnError)
	fs.StringVar(&f.exchange, "exchange", string(ExchangeBinanceFutures), "Exchange name")
	fs.StringVar(&f.interval, "interval", string(Interval1m), "Aggregation interval")
	fs.StringVar(&f.symbols, "symbols", "", "Comma-separated symbols, e.g. perpetual-BTC-USDT:USDT (default: every symbol your plan allows)")
	fs.IntVar(&f.count, "count", 0, "Stop after this many live rows; snapshot and replayed rows are printed but not counted (0: no limit)")
	fs.DurationVar(&f.duration, "duration", 0, "Stop after this long, e.g. 90s or 1h (0: no limit)")
	fs.StringVar(&f.since, "since", "", "Replay the bars from this time on before the live rows: an RFC 3339 time, e.g. 2026-11-09T10:00:00Z, or how long ago, e.g. 30m (1m and longer intervals)")
	fs.BoolVar(&f.replay, "replay", true, "After a reconnect, replay the bars missed while disconnected (1m and longer intervals)")
	return fs, f
}

// parseSince reads --since: an RFC 3339 time, or a duration back from now.
func parseSince(value string, now time.Time) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if at, err := time.Parse(time.RFC3339, value); err == nil {
		return at, nil
	}
	ago, err := time.ParseDuration(value)
	if err != nil || ago <= 0 {
		return time.Time{}, fmt.Errorf("--since must be an RFC 3339 time or a positive duration such as 30m, got %q", value)
	}
	return now.Add(-ago), nil
}

// parseArgs parses flags wherever they sit among the positional arguments;
// the flag package alone stops at the first positional one. On failure it
// returns the exit code, 0 when the user asked for help.
func (c *CLI) parseArgs(fs *flag.FlagSet, args []string, printUsage func(), helpCommand string) (positional []string, exitCode int, ok bool) {
	fs.SetOutput(c.Stderr)
	fs.Usage = func() {}

	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				printUsage()
				return nil, 0, false
			}
			fmt.Fprintf(c.Stderr, "Run '%s' for usage.\n", helpCommand)
			return nil, 2, false
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, 0, true
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func (c *CLI) runStream(args []string) int {
	if len(args) > 0 && isHelpArg(args[0]) {
		c.printStreamUsage()
		return 0
	}

	fs, f := newStreamFlagSet()
	positional, exitCode, ok := c.parseArgs(fs, args, c.printStreamUsage, "aperiodic stream help")
	if !ok {
		return exitCode
	}

	switch {
	case len(positional) == 0:
		fmt.Fprintln(c.Stderr, "Error: a dataset is required, e.g. 'aperiodic stream ohlcv'")
		return 1
	case len(positional) > 1:
		fmt.Fprintf(c.Stderr, "Error: unexpected arguments: %s\n", strings.Join(positional[1:], " "))
		return 1
	case f.count < 0:
		fmt.Fprintln(c.Stderr, "Error: --count must not be negative")
		return 1
	case f.duration < 0:
		fmt.Fprintln(c.Stderr, "Error: --duration must not be negative")
		return 1
	}
	since, err := parseSince(f.since, time.Now())
	if err != nil {
		fmt.Fprintf(c.Stderr, "Error: %v\n", err)
		return 1
	}
	if !since.IsZero() {
		if _, ok := streamReplaySteps[f.interval]; !ok {
			fmt.Fprintf(c.Stderr, "Error: --since needs an interval of 1m or longer, got %s\n", f.interval)
			return 1
		}
	}

	apiKey, keySource, ok := c.findAPIKey()
	if !ok {
		fmt.Fprintln(c.Stderr, missingKeyMessage)
		return 1
	}

	channel := StreamChannel{Dataset: positional[0], Exchange: f.exchange, Interval: f.interval}
	for _, symbol := range strings.Split(f.symbols, ",") {
		if symbol = strings.TrimSpace(symbol); symbol != "" {
			channel.Symbols = append(channel.Symbols, symbol)
		}
	}

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	var interrupted atomic.Value
	go func(done <-chan struct{}) {
		select {
		case sig := <-signals:
			interrupted.Store(sig)
			interrupt()
		case <-done:
		}
	}(ctx.Done())
	if f.duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.duration)
		defer cancel()
	}

	out := json.NewEncoder(c.Stdout)
	out.SetEscapeHTML(false)
	live := 0
	streamer := NewStreamer(apiKey, c.Env, []StreamChannel{channel}, StreamHandlers{
		Row: func(row StreamRow) bool {
			if err := out.Encode(row); err != nil {
				fmt.Fprintf(c.Stderr, "Warning: skipping a row: %v\n", err)
				return true
			}
			if !row.Snapshot && !row.Replay {
				live++
			}
			return f.count == 0 || live < f.count
		},
		Subscribed: func(granted []string, rejected []StreamRejection) {
			if len(granted) > 0 {
				fmt.Fprintf(c.Stderr, "Subscribed: %s\n", strings.Join(granted, ", "))
			}
			for _, r := range rejected {
				fmt.Fprintf(c.Stderr, "Rejected: %s (%s): %s\n", r.Channel, r.Code, r.Message)
			}
		},
		Unsubscribed: func(removed []string, rejected []StreamRejection) {
			if len(removed) > 0 {
				fmt.Fprintf(c.Stderr, "Unsubscribed: %s\n", strings.Join(removed, ", "))
			}
			for _, r := range rejected {
				fmt.Fprintf(c.Stderr, "Rejected: %s (%s): %s\n", r.Channel, r.Code, r.Message)
			}
		},
		Replayed: func(r StreamReplay) {
			if r.Unavailable {
				fmt.Fprintf(c.Stderr, "Replay unavailable for %s: fill the gap from the REST API\n", r.Channel)
				return
			}
			fmt.Fprintf(c.Stderr, "Replayed %s: %d bars, %d rows", r.Channel, r.Bars, r.Rows)
			if r.Bars > 0 && r.To != nil {
				fmt.Fprintf(c.Stderr, " (%s to %s)", formatBarTime(r.From), formatBarTime(*r.To))
			}
			if len(r.Missing) > 0 {
				fmt.Fprintf(c.Stderr, "; %d bars the server does not hold", len(r.Missing))
			}
			if r.FollowedUp {
				fmt.Fprint(c.Stderr, "; more to come")
			}
			fmt.Fprintln(c.Stderr)
		},
		ServerErr: func(code, message string) {
			fmt.Fprintf(c.Stderr, "Warning: server error %s: %s\n", code, message)
		},
		Reconnect: func(cause error, wait time.Duration, attempt int, connected bool) {
			what := "Connection lost"
			if !connected {
				what = "Connection failed"
			}
			fmt.Fprintf(c.Stderr, "%s (%v); reconnecting in %s (attempt %d)\n", what, cause, wait.Round(time.Millisecond), attempt)
		},
	})

	streamer.Since = since
	streamer.Replay = f.replay

	err = streamer.Run(ctx)
	if sig, ok := interrupted.Load().(os.Signal); ok {
		return signalExitCode(sig)
	}
	if err == nil {
		return 0
	}

	var handshake *StreamHandshakeError
	switch {
	case c.reportRejectedKey(statusOf(err), keySource):
	case errors.As(err, &handshake):
		fmt.Fprintf(c.Stderr, "Error connecting to the stream: %v\n", handshake)
	default:
		fmt.Fprintf(c.Stderr, "Error: %v\n", err)
	}
	return 1
}

func formatBarTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// signalExitCode follows the shell convention of 128 + the signal number.
func signalExitCode(sig os.Signal) int {
	if sig == syscall.SIGTERM {
		return 128 + 15
	}
	return 128 + 2
}

func (c *CLI) printStreamUsage() {
	out := c.Stdout
	fmt.Fprintln(out, "Aperiodic CLI Client: live stream")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Usage:")
	fmt.Fprintln(out, "  aperiodic stream <dataset> [flags]")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Prints one JSON line per row to stdout:")
	fmt.Fprintln(out, `  {"channel":"ohlcv.binance-futures.1m","snapshot":false,"data":{...}}`)
	fmt.Fprintln(out, "Snapshot rows (the latest row per symbol, sent on subscribe on some plans)")
	fmt.Fprintln(out, "have \"snapshot\":true. Subscriptions, rejections, reconnects and warnings go")
	fmt.Fprintln(out, "to stderr. After a reconnect, the bars missed meanwhile are replayed first")
	fmt.Fprintln(out, "(1m and longer intervals, as far back as the server keeps them), marked")
	fmt.Fprintln(out, "\"replay\":true; --since replays from a time of your choosing. A row can")
	fmt.Fprintln(out, "come twice; it has the same key, so overwrite it. Exits 1 if the key is")
	fmt.Fprintln(out, "refused, the plan has no live access, the")
	fmt.Fprintln(out, "connection limit is reached on the first connect, no channel is (or stays)")
	fmt.Fprintln(out, "subscribed, or the server ends the session for good. Ctrl-C exits 130,")
	fmt.Fprintln(out, "SIGTERM 143.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Environment:")
	fmt.Fprintln(out, "  APERIODIC_API_KEY     API key on a plan with live data (required)")
	fmt.Fprintln(out, "  APERIODIC_STREAM_URL  Stream endpoint (default "+DefaultStreamURL+")")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Flags:")
	fs, _ := newStreamFlagSet()
	fs.SetOutput(out)
	fs.PrintDefaults()
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Example:")
	fmt.Fprintln(out, "  aperiodic stream ohlcv --exchange binance-futures --interval 1m \\")
	fmt.Fprintln(out, "    --symbols perpetual-BTC-USDT:USDT,perpetual-ETH-USDT:USDT")
}
