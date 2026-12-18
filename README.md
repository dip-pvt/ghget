
# ghget

**ghget** (*github get*) is a fast Terminal User Interface (TUI) built in Go for discovering, inspecting, and running `install.sh` scripts from any GitHub user's public repositories.

## Features

- **Concurrent Scanning:** Uses a 10-worker pool to check up to 1,000 public repositories for an `install.sh` file in seconds.
- **Interactive Fuzzy Filtering:** Filter matching repositories in real time by name or description as results stream in.
- **Safe Script Preview:** Inspect the full `install.sh` inside a scrollable viewport before executing anything.
- **Terminal Escape Sanitization:** Automatically strips and flags hidden control characters (like `ESC` sequences) in remote scripts to prevent terminal injection tricks.
- **Full Interactive Execution:** Hands over the terminal cleanly during execution so `sudo` prompts, `[y/N]` confirmations, `stdout`, and `stderr` work just like a native shell run.

## Requirements

- **Go 1.21+** (for building from source)
- **bash** (for executing `install.sh` scripts)

## Installation

### Build from Source

```bash
git clone https://github.com<your-username>/ghget.git
cd ghget
go mod init ghget
go mod tidy
go build -o ghget ghget.go
```

Move the binary to a directory in your `$PATH`:

```bash
sudo mv ghget /usr/local/bin/
```

## Usage

Launch the interactive prompt to enter a GitHub username:

```bash
ghget
```

Or jump straight to a specific user's repositories:

```bash
ghget octocat
# @ prefix is also supported
ghget @octocat
```

### Avoiding GitHub API Rate Limits

Unauthenticated requests to the GitHub API are limited to **60 requests per hour** (note: `install.sh` existence checks run against `https://githubusercontent.com` and do not count toward this limit). To raise your limit to **5,000 requests per hour**, export a GitHub Personal Access Token:

```bash
export GITHUB_TOKEN=ghp_your_token_here
```

## Keybindings

| View | Key | Action |
| :--- | :--- | :--- |
| **Username Input** | `Enter` | Search user repositories |
| | `Esc` | Quit |
| **Repository List** | `↑` / `↓` (`Ctrl+P` / `Ctrl+N`) | Navigate repositories |
| | `PgUp` / `PgDown` | Jump a page |
| | *Any character* | Fuzzy-filter by repo name or description |
| | `Enter` | Fetch and preview `install.sh` |
| | `Esc` | Clear filter, or return to username input |
| **Script Preview** | `↑` / `↓` / `PgUp` / `PgDown` | Scroll through script |
| | `y` / `Y` | Execute `install.sh` locally |
| | `n` / `N` / `Esc` / `Enter` / `q` | Cancel and return to list |
| **Global** | `Ctrl+C` | Quit immediately |

## Making Your Repositories Compatible

To make your own configuration or tool repositories discoverable by `ghget`, place an executable-ready `install.sh` script in the root of your repository's default branch. During execution, `ghget` exports `GHGET_REPO=<owner>/<repo>` to the script's environment.

## Security Notice

`ghget` fetches and executes code from public repositories using your local user permissions. Always read the full script in the preview pane—and pay close attention to any control-character warnings—before pressing `y`.
