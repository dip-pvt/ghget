// ghget - "github get": browse a GitHub user's public repos that ship an
// install.sh, preview the script, and run it locally.
//
// Usage:
//   ghget              # prompts for a GitHub username
//   ghget <username>   # jumps straight to that user's repos
//
// Build:
//   go mod init ghget
//   go mod tidy
//   go build -o ghget ghget.go
//
// Optional: export GITHUB_TOKEN=... to avoid the 60 req/hour API rate limit
// (the install.sh checks themselves go through raw.githubusercontent.com and
// do not count against the API limit).
//
// Requires Go 1.21+ and bash on the machine that runs the install scripts.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const (
	workerCount   = 10
	maxScriptSize = 2 << 20 // 2 MiB
	maxRepoPages  = 10      // 10 * 100 = up to 1000 repos
)

var (
	httpClient   = &http.Client{Timeout: 15 * time.Second}
	usernameRe   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	accent       = lipgloss.Color("#7D56F4")
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(accent)
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	nameStyle    = lipgloss.NewStyle().Bold(true)
	selStyle     = lipgloss.NewStyle().Bold(true).Foreground(accent)
	okStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	errStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	warnStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	promptStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("255"))
	headerBorder = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
)

// ───────────────────────────── data ─────────────────────────────

type repo struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	DefaultBranch string `json:"default_branch"`
	Stars         int    `json:"stargazers_count"`
	Fork          bool   `json:"fork"`
	Archived      bool   `json:"archived"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

func (r repo) owner(fallback string) string {
	if r.Owner.Login != "" {
		return r.Owner.Login
	}
	return fallback
}

func (r repo) rawURL(fallbackOwner string) string {
	branch := r.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/install.sh",
		r.owner(fallbackOwner), r.Name, branch)
}

// ───────────────────────────── messages ─────────────────────────────

type reposMsg struct {
	gen   int
	repos []repo
	err   error
}

type scanMsg struct {
	gen int
	r   repo
	ok  bool
}

type scanDoneMsg struct{ gen int }

type scriptMsg struct {
	gen     int
	content string
	err     error
}

type runDoneMsg struct {
	repo string
	err  error
}

// ───────────────────────────── network ─────────────────────────────

func newRequest(ctx context.Context, method, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ghget")
	return req, nil
}

func fetchRepoPage(ctx context.Context, user string, page int) ([]repo, error) {
	url := fmt.Sprintf("https://api.github.com/users/%s/repos?per_page=100&page=%d&type=owner&sort=pushed", user, page)
	req, err := newRequest(ctx, "GET", url)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("GitHub user %q not found", user)
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub API rate limit hit (set GITHUB_TOKEN to raise it)")
	default:
		return nil, fmt.Errorf("GitHub API returned %s", resp.Status)
	}
	var batch []repo
	if err := json.NewDecoder(resp.Body).Decode(&batch); err != nil {
		return nil, err
	}
	return batch, nil
}

func fetchRepos(ctx context.Context, gen int, user string) tea.Cmd {
	return func() tea.Msg {
		var all []repo
		for page := 1; page <= maxRepoPages; page++ {
			batch, err := fetchRepoPage(ctx, user, page)
			if err != nil {
				return reposMsg{gen: gen, err: err}
			}
			all = append(all, batch...)
			if len(batch) < 100 {
				break
			}
		}
		return reposMsg{gen: gen, repos: all}
	}
}

func hasInstallSh(ctx context.Context, user string, r repo) bool {
	req, err := newRequest(ctx, "HEAD", r.rawURL(user))
	if err != nil {
		return false
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// startScan checks every repo for install.sh using a pool of workerCount
// goroutines and streams results as they arrive.
func startScan(ctx context.Context, gen int, user string, repos []repo) <-chan scanMsg {
	out := make(chan scanMsg)
	jobs := make(chan repo)

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				if ctx.Err() != nil {
					continue
				}
				ok := hasInstallSh(ctx, user, r)
				select {
				case out <- scanMsg{gen: gen, r: r, ok: ok}:
				case <-ctx.Done():
				}
			}
		}()
	}

	go func() {
		defer func() {
			close(jobs)
			wg.Wait()
			close(out)
		}()
		for _, r := range repos {
			select {
			case jobs <- r:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func waitScan(ch <-chan scanMsg, gen int) tea.Cmd {
	return func() tea.Msg {
		v, ok := <-ch
		if !ok {
			return scanDoneMsg{gen: gen}
		}
		return v
	}
}

func fetchScript(ctx context.Context, gen int, user string, r repo) tea.Cmd {
	return func() tea.Msg {
		req, err := newRequest(ctx, "GET", r.rawURL(user))
		if err != nil {
			return scriptMsg{gen: gen, err: err}
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return scriptMsg{gen: gen, err: err}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return scriptMsg{gen: gen, err: fmt.Errorf("install.sh fetch failed: %s", resp.Status)}
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxScriptSize+1))
		if err != nil {
			return scriptMsg{gen: gen, err: err}
		}
		if len(data) > maxScriptSize {
			return scriptMsg{gen: gen, err: fmt.Errorf("install.sh is larger than %d MiB, refusing", maxScriptSize>>20)}
		}
		return scriptMsg{gen: gen, content: string(data)}
	}
}

// ───────────────────────────── helpers ─────────────────────────────

// fuzzyScore does a case-insensitive subsequence match. Higher is better.
func fuzzyScore(query, s string) (int, bool) {
	q := []rune(strings.ToLower(query))
	t := []rune(strings.ToLower(s))
	qi, score, last := 0, 0, -2
	for i := 0; i < len(t) && qi < len(q); i++ {
		if t[i] != q[qi] {
			continue
		}
		score++
		if last == i-1 {
			score += 3 // consecutive characters
		}
		if i == 0 || t[i-1] == '-' || t[i-1] == '_' || t[i-1] == ' ' || t[i-1] == '.' {
			score += 3 // word start
		}
		last = i
		qi++
	}
	if qi < len(q) {
		return 0, false
	}
	return score*10 - len(t), true
}

func trunc(s string, n int) string {
	r := []rune(s)
	if n <= 0 {
		return ""
	}
	if len(r) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return string(r[:n-1]) + "…"
}

// sanitize makes remote script text safe to draw in a terminal: control
// characters (especially ESC) are replaced so a script cannot smuggle
// terminal escape sequences into the preview. Returns the number replaced.
func sanitize(s string) (string, int) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	replaced := 0
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteRune(r)
		case r == '\t':
			b.WriteString("    ")
		case r == 0x1b:
			b.WriteString("␛")
			replaced++
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			b.WriteString("·")
			replaced++
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), replaced
}

func hardWrap(s string, width int) string {
	if width < 10 {
		width = 10
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		r := []rune(line)
		for len(r) > width {
			out = append(out, string(r[:width]))
			r = r[width:]
		}
		out = append(out, string(r))
	}
	return strings.Join(out, "\n")
}

// ───────────────────────────── model ─────────────────────────────

type state int

const (
	stInput state = iota
	stLoading
	stList
	stPreview
)

type model struct {
	st state

	user   string
	input  textinput.Model
	filter textinput.Model
	vp     viewport.Model
	spin   spinner.Model

	found   []repo // repos that have install.sh (sorted by name)
	visible []repo // found, after filtering
	cursor  int
	offset  int

	total, checked int
	scanning       bool
	scanCh         <-chan scanMsg

	selected      repo
	script        string
	scriptRepaced int

	status string
	err    string

	gen    int
	ctx    context.Context
	cancel context.CancelFunc

	w, h int
}

func newModel(initialUser string) *model {
	in := textinput.New()
	in.Placeholder = "octocat"
	in.Prompt = "@ "
	in.CharLimit = 39
	in.Focus()

	f := textinput.New()
	f.Placeholder = "type to filter…"
	f.Prompt = "/ "
	f.CharLimit = 64

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(accent)

	vp := viewport.New(80, 20)

	return &model{
		st: stInput, user: initialUser, input: in, filter: f, spin: sp, vp: vp,
		w: 80, h: 24,
	}
}

func (m *model) Init() tea.Cmd {
	if m.user != "" {
		return tea.Batch(textinput.Blink, m.begin(m.user))
	}
	return textinput.Blink
}

// begin starts loading a user's repos, cancelling any earlier work.
func (m *model) begin(user string) tea.Cmd {
	if m.cancel != nil {
		m.cancel()
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.gen++
	m.user = user
	m.st = stLoading
	m.err, m.status = "", ""
	m.found, m.visible = nil, nil
	m.cursor, m.offset = 0, 0
	m.total, m.checked = 0, 0
	m.scanning = false
	m.filter.SetValue("")
	return tea.Batch(m.spin.Tick, fetchRepos(m.ctx, m.gen, user))
}

func (m *model) refilter(keepCursor bool) {
	prev := ""
	if keepCursor && m.cursor < len(m.visible) {
		prev = m.visible[m.cursor].Name
	}
	q := strings.TrimSpace(m.filter.Value())
	if q == "" {
		m.visible = append([]repo(nil), m.found...)
	} else {
		type scored struct {
			r repo
			s int
		}
		var hits []scored
		for _, r := range m.found {
			if s, ok := fuzzyScore(q, r.Name); ok {
				hits = append(hits, scored{r, s + 1000})
			} else if s, ok := fuzzyScore(q, r.Description); ok {
				hits = append(hits, scored{r, s})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].s > hits[j].s })
		m.visible = m.visible[:0]
		for _, h := range hits {
			m.visible = append(m.visible, h.r)
		}
	}
	m.cursor = 0
	if prev != "" {
		for i, r := range m.visible {
			if r.Name == prev {
				m.cursor = i
				break
			}
		}
	}
}

func (m *model) listRows() int {
	rows := m.h - 9
	if rows < 3 {
		rows = 3
	}
	return rows
}

func (m *model) layoutPreview() {
	m.vp.Width = m.w
	m.vp.Height = m.h - 7
	if m.vp.Height < 3 {
		m.vp.Height = 3
	}
	text, n := sanitize(m.script)
	m.scriptRepaced = n
	m.vp.SetContent(hardWrap(text, m.w-1))
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.input.Width = max(10, min(40, m.w-6))
		m.filter.Width = max(10, m.w-6)
		if m.st == stPreview {
			m.layoutPreview()
		}
		return m, nil

	case spinner.TickMsg:
		if m.st != stLoading && !m.scanning {
			return m, nil // stop ticking when idle
		}
		var c tea.Cmd
		m.spin, c = m.spin.Update(msg)
		return m, c

	case reposMsg:
		if msg.gen != m.gen {
			return m, nil
		}
		if msg.err != nil {
			m.st = stInput
			m.err = msg.err.Error()
			m.input.SetValue(m.user)
			return m, m.input.Focus()
		}
		m.st = stList
		m.total = len(msg.repos)
		m.scanning = m.total > 0
		focus := m.filter.Focus()
		if !m.scanning {
			return m, focus
		}
		m.scanCh = startScan(m.ctx, m.gen, m.user, msg.repos)
		return m, tea.Batch(focus, waitScan(m.scanCh, m.gen), m.spin.Tick)

	case scanMsg:
		if msg.gen != m.gen {
			return m, nil
		}
		m.checked++
		if msg.ok {
			m.found = append(m.found, msg.r)
			sort.Slice(m.found, func(i, j int) bool {
				return strings.ToLower(m.found[i].Name) < strings.ToLower(m.found[j].Name)
			})
			m.refilter(true)
		}
		return m, waitScan(m.scanCh, m.gen)

	case scanDoneMsg:
		if msg.gen == m.gen {
			m.scanning = false
		}
		return m, nil

	case scriptMsg:
		if msg.gen != m.gen {
			return m, nil
		}
		if msg.err != nil {
			m.status = errStyle.Render("✗ " + msg.err.Error())
			return m, nil
		}
		m.script = msg.content
		m.st = stPreview
		m.layoutPreview()
		m.vp.GotoTop()
		return m, nil

	case runDoneMsg:
		m.st = stList
		if msg.err != nil {
			m.status = errStyle.Render(fmt.Sprintf("✗ %s: %v", msg.repo, msg.err))
		} else {
			m.status = okStyle.Render(fmt.Sprintf("✓ %s: install.sh finished successfully", msg.repo))
		}
		return m, m.filter.Focus()

	case tea.KeyMsg:
		return m.onKey(msg)
	}

	// cursor blink, mouse wheel, etc.
	var c tea.Cmd
	switch m.st {
	case stInput:
		m.input, c = m.input.Update(msg)
	case stList:
		m.filter, c = m.filter.Update(msg)
	case stPreview:
		m.vp, c = m.vp.Update(msg)
	}
	return m, c
}

func (m *model) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		if m.cancel != nil {
			m.cancel()
		}
		return m, tea.Quit
	}

	switch m.st {
	case stInput:
		switch key {
		case "esc":
			return m, tea.Quit
		case "enter":
			u := strings.TrimPrefix(strings.TrimSpace(m.input.Value()), "@")
			if u == "" {
				return m, nil
			}
			if !usernameRe.MatchString(u) {
				m.err = "that doesn't look like a valid GitHub username"
				return m, nil
			}
			return m, m.begin(u)
		}
		var c tea.Cmd
		m.input, c = m.input.Update(msg)
		return m, c

	case stLoading:
		if key == "esc" {
			if m.cancel != nil {
				m.cancel()
			}
			m.gen++
			m.st = stInput
			m.input.SetValue(m.user)
			return m, m.input.Focus()
		}
		return m, nil

	case stList:
		rows := m.listRows()
		switch key {
		case "up", "ctrl+p":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "ctrl+n":
			if m.cursor < len(m.visible)-1 {
				m.cursor++
			}
		case "pgup":
			m.cursor = max(0, m.cursor-rows)
		case "pgdown":
			m.cursor = min(max(0, len(m.visible)-1), m.cursor+rows)
		case "esc":
			if m.filter.Value() != "" {
				m.filter.SetValue("")
				m.refilter(false)
				return m, nil
			}
			if m.cancel != nil {
				m.cancel()
			}
			m.gen++
			m.scanning = false
			m.st = stInput
			m.input.SetValue(m.user)
			return m, m.input.Focus()
		case "enter":
			if len(m.visible) == 0 {
				return m, nil
			}
			m.selected = m.visible[m.cursor]
			m.status = dimStyle.Render("fetching install.sh for " + m.selected.Name + "…")
			return m, fetchScript(m.ctx, m.gen, m.user, m.selected)
		default:
			before := m.filter.Value()
			var c tea.Cmd
			m.filter, c = m.filter.Update(msg)
			if m.filter.Value() != before {
				m.refilter(false)
				m.status = ""
			}
			return m, c
		}
		return m, nil

	case stPreview:
		switch key {
		case "y", "Y":
			return m, m.runScript()
		case "n", "N", "esc", "enter", "q":
			m.st = stList
			m.status = dimStyle.Render("cancelled — nothing was run")
			return m, m.filter.Focus()
		}
		var c tea.Cmd
		m.vp, c = m.vp.Update(msg)
		return m, c
	}
	return m, nil
}

// runScript saves exactly the script the user just reviewed to a temp file
// and runs it with the terminal handed over, so stdout, stderr and any
// prompts (sudo, y/n questions…) behave like a normal shell run.
func (m *model) runScript() tea.Cmd {
	full := m.selected.owner(m.user) + "/" + m.selected.Name

	f, err := os.CreateTemp("", "ghget-*.sh")
	if err != nil {
		m.st = stList
		m.status = errStyle.Render("✗ could not create temp file: " + err.Error())
		return nil
	}
	path := f.Name()
	if _, err := f.WriteString(m.script); err != nil {
		f.Close()
		os.Remove(path)
		m.st = stList
		m.status = errStyle.Render("✗ could not write temp file: " + err.Error())
		return nil
	}
	f.Close()

	const wrapper = `printf '\n\033[1m▶ ghget: running install.sh from %s\033[0m\n\n' "$2"
bash "$1"
ec=$?
printf '\n\033[1m──── install.sh exited with code %s ────\033[0m\n' "$ec"
printf 'Press Enter to return to ghget... '
read -r _
exit "$ec"`

	c := exec.Command("bash", "-c", wrapper, "ghget", path, full)
	c.Env = append(os.Environ(), "GHGET_REPO="+full)
	return tea.ExecProcess(c, func(err error) tea.Msg {
		os.Remove(path)
		return runDoneMsg{repo: full, err: err}
	})
}

// ───────────────────────────── views ─────────────────────────────

func (m *model) View() string {
	switch m.st {
	case stInput:
		return m.viewInput()
	case stLoading:
		return m.viewLoading()
	case stList:
		return m.viewList()
	case stPreview:
		return m.viewPreview()
	}
	return ""
}

func (m *model) header(right string) string {
	return titleStyle.Render(" ghget ") + " " + dimStyle.Render(right)
}

func (m *model) viewInput() string {
	var b strings.Builder
	b.WriteString(m.header("github get — install from any profile") + "\n\n")
	b.WriteString(promptStyle.Render("GitHub username") + "\n")
	b.WriteString(m.input.View() + "\n\n")
	if m.err != "" {
		b.WriteString(errStyle.Render("✗ "+m.err) + "\n\n")
	}
	b.WriteString(dimStyle.Render("enter search · esc quit"))
	return b.String()
}

func (m *model) viewLoading() string {
	return m.header("@"+m.user) + "\n\n" +
		m.spin.View() + " Fetching repositories…\n\n" +
		dimStyle.Render("esc back · ctrl+c quit")
}

func (m *model) renderItem(r repo, selected bool) string {
	meta := fmt.Sprintf("★%d", r.Stars)
	if r.Fork {
		meta += " fork"
	}
	if r.Archived {
		meta += " archived"
	}
	const nameW = 28
	name := trunc(r.Name, nameW)
	pad := strings.Repeat(" ", max(0, nameW-len([]rune(name))))
	descW := m.w - 2 - nameW - 2 - len([]rune(meta)) - 2
	desc := trunc(r.Description, descW)

	if selected {
		return selStyle.Render("❯ "+name) + pad + "  " + dimStyle.Render(meta) + "  " + desc
	}
	return "  " + nameStyle.Render(name) + pad + "  " + dimStyle.Render(meta) + "  " + dimStyle.Render(desc)
}

func (m *model) viewList() string {
	var b strings.Builder
	b.WriteString(m.header("@"+m.user) + "\n")

	if m.scanning {
		b.WriteString(m.spin.View() + fmt.Sprintf(" checking repos %d/%d · %d with install.sh\n\n",
			m.checked, m.total, len(m.found)))
	} else {
		b.WriteString(dimStyle.Render(fmt.Sprintf("  %d repos checked · %d with install.sh",
			m.total, len(m.found))) + "\n\n")
	}
	b.WriteString(m.filter.View() + "\n\n")

	rows := m.listRows()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+rows {
		m.offset = m.cursor - rows + 1
	}
	if m.offset < 0 {
		m.offset = 0
	}

	switch {
	case len(m.visible) == 0 && m.scanning:
		b.WriteString(dimStyle.Render("  searching…") + "\n")
		rows--
	case len(m.visible) == 0 && len(m.found) == 0:
		b.WriteString(dimStyle.Render("  no public repos with install.sh found") + "\n")
		rows--
	case len(m.visible) == 0:
		b.WriteString(dimStyle.Render("  no matches") + "\n")
		rows--
	default:
		end := min(len(m.visible), m.offset+rows)
		for i := m.offset; i < end; i++ {
			b.WriteString(m.renderItem(m.visible[i], i == m.cursor) + "\n")
		}
		rows -= end - m.offset
	}
	for ; rows > 0; rows-- {
		b.WriteString("\n")
	}

	b.WriteString("\n" + m.status + "\n")
	b.WriteString(dimStyle.Render("↑/↓ navigate · type to filter · enter preview · esc back · ctrl+c quit"))
	return b.String()
}

func (m *model) viewPreview() string {
	var b strings.Builder
	full := m.selected.owner(m.user) + "/" + m.selected.Name
	b.WriteString(m.header(full+"/install.sh") + "  " +
		dimStyle.Render(fmt.Sprintf("%3.0f%%", m.vp.ScrollPercent()*100)) + "\n")
	b.WriteString(headerBorder.Render(strings.Repeat("─", max(1, m.w))) + "\n")
	b.WriteString(m.vp.View() + "\n")
	b.WriteString(headerBorder.Render(strings.Repeat("─", max(1, m.w))) + "\n")
	if m.scriptRepaced > 0 {
		b.WriteString(warnStyle.Render(fmt.Sprintf("⚠ %d hidden control characters were replaced above (possible terminal escape tricks)", m.scriptRepaced)) + "\n")
	} else {
		b.WriteString(warnStyle.Render("⚠ This script will run on your machine with your permissions. Read it first.") + "\n")
	}
	b.WriteString(promptStyle.Render("Run this script? [y/N] ") + dimStyle.Render("(↑/↓ pgup/pgdn scroll)"))
	return b.String()
}

// ───────────────────────────── main ─────────────────────────────

func main() {
	user := ""
	if len(os.Args) > 1 {
		arg := os.Args[1]
		if arg == "-h" || arg == "--help" {
			fmt.Println("ghget — browse and run install.sh from a GitHub user's public repos\n\n" +
				"usage:\n  ghget              prompt for a username\n  ghget <username>   open that user's repos\n\n" +
				"env:\n  GITHUB_TOKEN       optional, raises the GitHub API rate limit")
			return
		}
		user = strings.TrimPrefix(arg, "@")
		if !usernameRe.MatchString(user) {
			fmt.Fprintf(os.Stderr, "ghget: %q is not a valid GitHub username\n", arg)
			os.Exit(2)
		}
	}

	m := newModel(user)
	p := tea.NewProgram(m, tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "ghget:", err)
		os.Exit(1)
	}
}
