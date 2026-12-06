package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/server"
	"github.com/miekg/dns"
	"github.com/rivo/uniseg"
	"golang.org/x/term"
)

const (
	statusRefreshInterval = time.Second
	rankingTypeWidth      = 10
	rankingProfileWidth   = 12
	rankingHitWidth       = len("HIT COUNT")
	rankingColumnGap      = 2
	rankingMinDomainWidth = 6
	rankingRightPadding   = 2
)

func isInteractiveStatus(in, out *os.File) bool {
	return os.Getenv("TERM") != "dumb" && term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd()))
}

type statusEvent int

type statusInput struct {
	event   statusEvent
	err     error
	x, y    int
	button  int
	release bool
}

const (
	statusUp statusEvent = iota
	statusDown
	statusPageUp
	statusPageDown
	statusQuit
	statusMouse
)

type statusRegion struct {
	left, right, top, bottom int
	thumbStart, thumbSize    int
}

func (r statusRegion) contains(x, y int) bool {
	return r.top > 0 && x >= r.left && x <= r.right && y >= r.top-2 && y <= r.bottom+1
}

func readStatusKeys(in io.Reader, events chan<- statusInput, done <-chan struct{}) {
	reader := bufio.NewReader(in)
	reportError := func(err error) {
		select {
		case events <- statusInput{err: err}:
		case <-done:
		}
	}
	for {
		key, err := reader.ReadByte()
		if err != nil {
			reportError(err)
			return
		}
		var input statusInput
		switch key {
		case 'q', 'Q', 3:
			input.event = statusQuit
		case 'k':
			input.event = statusUp
		case 'j':
			input.event = statusDown
		case 27:
			next, err := reader.ReadByte()
			if err != nil {
				reportError(err)
				return
			}
			if next != '[' && next != 'O' {
				continue
			}
			key, err = reader.ReadByte()
			if err != nil {
				reportError(err)
				return
			}
			switch key {
			case 'A':
				input.event = statusUp
			case 'B':
				input.event = statusDown
			case '5', '6':
				end, err := reader.ReadByte()
				if err != nil {
					reportError(err)
					return
				}
				if end != '~' {
					continue
				}
				if key == '5' {
					input.event = statusPageUp
				} else {
					input.event = statusPageDown
				}
			case '<':
				var sequence strings.Builder
				for sequence.Len() < 32 {
					part, err := reader.ReadByte()
					if err != nil {
						reportError(err)
						return
					}
					if part == 'M' || part == 'm' {
						values := strings.Split(sequence.String(), ";")
						if len(values) == 3 {
							button, e1 := strconv.Atoi(values[0])
							x, e2 := strconv.Atoi(values[1])
							y, e3 := strconv.Atoi(values[2])
							if e1 == nil && e2 == nil && e3 == nil && button >= 0 && x > 0 && y > 0 {
								input = statusInput{event: statusMouse, button: button, x: x, y: y, release: part == 'm'}
							}
						}
						break
					}
					sequence.WriteByte(part)
				}
				if input.event != statusMouse {
					continue
				}
			default:
				continue
			}
		default:
			continue
		}
		select {
		case events <- input:
		case <-done:
			return
		}
		if input.event == statusQuit {
			return
		}
	}
}

func interactiveStatus(in, out *os.File) (resultErr error) {
	state, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return fmt.Errorf("enter terminal mode: %w", err)
	}
	defer func() {
		_, screenErr := io.WriteString(out, "\x1b[?1002l\x1b[?1006l\x1b[?25h\x1b[?1049l")
		if screenErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("restore screen: %w", screenErr))
		}
		if err := term.Restore(int(in.Fd()), state); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("restore terminal: %w", err))
		}
	}()
	if _, err := io.WriteString(out, "\x1b[?1049h\x1b[?25l\x1b[?1002h\x1b[?1006h"); err != nil {
		return fmt.Errorf("open status screen: %w", err)
	}

	done := make(chan struct{})
	defer close(done)
	events := make(chan statusInput)
	go readStatusKeys(in, events, done)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGWINCH, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	ticker := time.NewTicker(statusRefreshInterval)
	defer ticker.Stop()

	type statusResult struct {
		status *server.ServiceStatus
		err    error
	}
	updates := make(chan statusResult, 1)
	fetching := false
	var status *server.ServiceStatus
	statusErr := errors.New("Waiting for service status")
	fetch := func() {
		fetching = true
		go func() {
			next, err := server.RunningServiceStatus(true)
			updates <- statusResult{status: next, err: err}
		}()
	}
	offset, page, maxOffset := 0, 1, 0
	var region statusRegion
	dragging, dragOffset := false, 0
	draw := func() error {
		width, height, err := term.GetSize(int(out.Fd()))
		if err != nil {
			return fmt.Errorf("read terminal size: %w", err)
		}
		var frame string
		var currentOffset, currentPage, currentMax int
		var currentRegion statusRegion
		if statusErr != nil {
			frame, currentOffset, currentPage, currentMax, currentRegion = unavailableStatusFrame(statusErr, width, height)
		} else {
			frame, currentOffset, currentPage, currentMax, currentRegion = statusFrame(status, width, height, offset)
		}
		offset, page, maxOffset = currentOffset, currentPage, currentMax
		region = currentRegion
		if _, err := io.WriteString(out, frame); err != nil {
			return fmt.Errorf("draw status: %w", err)
		}
		return nil
	}
	if err := draw(); err != nil {
		return err
	}
	fetch()
	for {
		select {
		case input := <-events:
			if input.err != nil {
				return fmt.Errorf("read terminal input: %w", input.err)
			}
			switch input.event {
			case statusQuit:
				return nil
			case statusUp:
				offset--
			case statusDown:
				offset++
			case statusPageUp:
				offset -= page
			case statusPageDown:
				offset += page
			case statusMouse:
				if input.release {
					dragging = false
					continue
				}
				if input.button&64 != 0 {
					if !region.contains(input.x, input.y) {
						continue
					}
					switch input.button & 3 {
					case 0:
						offset -= 3
					case 1:
						offset += 3
					default:
						continue
					}
				} else {
					if input.button&32 == 0 {
						if input.button&3 != 0 || input.x != region.right-1 || input.y < region.top || input.y > region.bottom || maxOffset == 0 {
							continue
						}
						dragging = true
						dragOffset = region.thumbSize / 2
						if input.y >= region.thumbStart && input.y < region.thumbStart+region.thumbSize {
							dragOffset = input.y - region.thumbStart
						}
					} else if !dragging {
						continue
					}
					track := page - region.thumbSize
					if track > 0 {
						pos := max(0, min(input.y-region.top-dragOffset, track))
						offset = (pos*maxOffset + track/2) / track
					}
				}
			}
			offset = max(0, min(offset, maxOffset))
			if err := draw(); err != nil {
				return err
			}
		case sig := <-signals:
			if sig != syscall.SIGWINCH {
				return fmt.Errorf("interrupted by %s", sig)
			}
			if err := draw(); err != nil {
				return err
			}
		case <-ticker.C:
			if !fetching {
				fetch()
			}
		case update := <-updates:
			fetching = false
			status, statusErr = update.status, update.err
			if statusErr != nil {
				dragging = false
			}
			if err := draw(); err != nil {
				return err
			}
		}
	}
}

func unavailableStatusFrame(err error, width, height int) (string, int, int, int, statusRegion) {
	minWidth := uniseg.StringWidth(boxPrefix) + rankingMinDomainWidth + 1 + rankingTypeWidth + 1 + rankingHitWidth + rankingRightPadding + 3
	if width < minWidth || height < 8 {
		return "\x1b[H\x1b[2J" + fitStatusLine("Terminal too small; resize or press q", width), 0, 1, 0, statusRegion{}
	}
	boxWidth := width - 1
	border := "╭─ SERVICE " + strings.Repeat("─", boxWidth-uniseg.StringWidth("╭─ SERVICE ")-1) + "╮"
	bottom := "╰" + strings.Repeat("─", boxWidth-2) + "╯"
	root := err
	unwrapped := false
	for errors.Unwrap(root) != nil {
		root = errors.Unwrap(root)
		unwrapped = true
	}
	message := cleanText(err.Error())
	if unwrapped {
		message = cleanText(root.Error()) + ": " + message
	}
	var fields bytes.Buffer
	out := &layoutWriter{Writer: &fields, width: boxWidth - 2}
	writeField(out, "Status", "Unavailable")
	writeField(out, "Error", truncateStatusDomain(message, max(1, boxWidth-19)))
	writeField(out, "Cache", "Unavailable")
	writeField(out, "Ranking", "Unavailable")
	lines := strings.Split(strings.TrimSuffix(fields.String(), "\n"), "\n")
	var frame strings.Builder
	frame.WriteString("\x1b[H\x1b[2J")
	for i, line := range append(append([]string{border}, lines...), bottom) {
		fmt.Fprintf(&frame, "\x1b[%d;1H%s", i+1, line)
		if i > 0 && i <= len(lines) {
			frame.WriteString(strings.Repeat(" ", max(0, boxWidth-1-uniseg.StringWidth(line))))
			frame.WriteString("│")
		}
	}
	fmt.Fprintf(&frame, "\x1b[%d;1H%s", len(lines)+3, fitStatusLine("q quit | Retrying every 1s", boxWidth))
	return frame.String(), 0, 1, 0, statusRegion{}
}

func statusFrame(status *server.ServiceStatus, width, height, offset int) (string, int, int, int, statusRegion) {
	profileWidth := statusProfileWidth(status.Ranking)
	hitWidth := statusHitWidth(status.Ranking)
	minWidth := uniseg.StringWidth(boxPrefix) + rankingMinDomainWidth + 1 + rankingTypeWidth + rankingColumnGap*2 + profileWidth + hitWidth + rankingRightPadding + 3
	if width < minWidth || height < 8 {
		return "\x1b[H\x1b[2J" + fitStatusLine("Terminal too small; resize or press q", width), 0, 1, 0, statusRegion{}
	}
	boxWidth := width - 1
	contentWidth := boxWidth - 2
	rankingWidth := contentWidth - rankingRightPadding
	border := func(title string) string {
		prefix := "╭─ " + title + " "
		return prefix + strings.Repeat("─", max(0, boxWidth-uniseg.StringWidth(prefix)-1)) + "╮"
	}
	bottom := "╰" + strings.Repeat("─", boxWidth-2) + "╯"
	boxLine := func(text string) string {
		return text + strings.Repeat(" ", max(0, boxWidth-1-uniseg.StringWidth(text))) + "│"
	}
	var head bytes.Buffer
	out := &layoutWriter{Writer: &head, width: contentWidth}
	writeField(out, "Status", "Running")
	writeField(out, "Listen", fmt.Sprintf(":%d UDP / TCP", status.Port))
	writeField(out, "Sockets", formatProtocolCounts(status.Sockets))
	writeField(out, "In-Flight", formatProtocolCounts(status.InFlight))
	service := strings.Split(strings.TrimSuffix(head.String(), "\n"), "\n")
	head.Reset()
	writeField(out, "Status", enabledText(status.CacheEnabled))
	writeField(out, "Entries", fmt.Sprintf("%d / %d", status.Entries, status.CacheSize))
	var types []string
	for _, rr := range status.CacheTypes {
		types = append(types, dns.Type(rr).String())
	}
	if len(types) == 0 {
		types = []string{"(none)"}
	}
	writeField(out, "Record Types", strings.Join(types, ", "))
	writeField(out, "Prefetch", enabledText(status.CachePrefetch))
	cacheLines := strings.Split(strings.TrimSuffix(head.String(), "\n"), "\n")
	head.Reset()
	fmt.Fprintln(out, statusRankingRow(rankingWidth, "DOMAIN", "TYPE", "PROFILE", "HIT COUNT", profileWidth, hitWidth))
	columns := strings.Split(strings.TrimSuffix(head.String(), "\n"), "\n")
	var header []string
	header = append(header, border("SERVICE"))
	for _, line := range service {
		header = append(header, boxLine(line))
	}
	header = append(header, bottom, border("CACHE"))
	for _, line := range cacheLines {
		header = append(header, boxLine(line))
	}
	header = append(header, bottom, border("CACHE HIT RANKING"))
	for _, line := range columns {
		header = append(header, boxLine(line))
	}
	page := height - len(header) - 2
	if page < 1 {
		return "\x1b[H\x1b[2J" + fitStatusLine("Terminal too small; resize or press q", width), 0, 1, 0, statusRegion{}
	}

	rowCount := max(1, len(status.Ranking))
	maxOffset := max(0, rowCount-page)
	offset = max(0, min(offset, maxOffset))
	thumbSize, thumbStart := 0, 0
	if maxOffset > 0 {
		thumbSize = max(1, page*page/rowCount)
		thumbStart = offset * (page - thumbSize) / maxOffset
	}
	region := statusRegion{
		left: 1, right: boxWidth, top: len(header) + 1, bottom: len(header) + page,
		thumbStart: len(header) + 1 + thumbStart, thumbSize: thumbSize,
	}
	var frame strings.Builder
	frame.WriteString("\x1b[H")
	row := 1
	writeRow := func(text string) {
		fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[2K%s", row, text)
		row++
	}
	for _, line := range header {
		writeRow(line)
	}
	for i := 0; i < page; i++ {
		line, bar := "│", " "
		if index := offset + i; index < len(status.Ranking) {
			entry := status.Ranking[index]
			line = statusRankingRow(rankingWidth, entry.Domain, dns.Type(entry.QueryType).String(), cacheProfileLabel(entry), strconv.Itoa(entry.HitCount), profileWidth, hitWidth)
		} else if len(status.Ranking) == 0 && i == 0 {
			line = boxPrefix + "(none)"
		}
		if maxOffset > 0 {
			bar = "│"
			if i >= thumbStart && i < thumbStart+thumbSize {
				bar = "█"
			}
		}
		writeRow(line + strings.Repeat(" ", max(0, contentWidth-uniseg.StringWidth(line))) + bar + "│")
	}
	writeRow(bottom)
	writeRow(fitStatusLine(fmt.Sprintf("q quit | Wheel/↑↓ PgUp/PgDn | %d entries | %ds", status.Entries, statusRefreshInterval/time.Second), boxWidth))
	return frame.String(), offset, page, maxOffset, region
}

func statusRankingRow(width int, domain, queryType, profile, hits string, profileWidth, hitWidth int) string {
	domainWidth := width - uniseg.StringWidth(boxPrefix) - 1 - rankingTypeWidth - rankingColumnGap*2 - profileWidth - hitWidth
	domain = truncateStatusDomain(cleanText(domain), domainWidth)
	gap := strings.Repeat(" ", rankingColumnGap)
	return fmt.Sprintf("%s%s%s %-*s%s%-*s%s%*s", boxPrefix, domain, strings.Repeat(" ", domainWidth-uniseg.StringWidth(domain)),
		rankingTypeWidth, queryType, gap, profileWidth, profile, gap, hitWidth, hits)
}

func cacheProfileLabel(entry cache.EntryStatus) string {
	if entry.Profile != "" {
		return entry.Profile
	}
	if entry.DNSSEC {
		return "EDNS+DO"
	}
	if entry.EDNS {
		return "EDNS"
	}
	return "STD"
}

func statusProfileWidth(entries []cache.EntryStatus) int {
	width := rankingProfileWidth
	for _, entry := range entries {
		width = max(width, uniseg.StringWidth(cacheProfileLabel(entry)))
	}
	return width
}

func statusHitWidth(entries []cache.EntryStatus) int {
	width := rankingHitWidth
	for _, entry := range entries {
		width = max(width, uniseg.StringWidth(strconv.Itoa(entry.HitCount)))
	}
	return width
}

func truncateStatusDomain(domain string, width int) string {
	if uniseg.StringWidth(domain) <= width {
		return domain
	}
	if width <= 0 {
		return ""
	}
	var result strings.Builder
	columns := 0
	graphemes := uniseg.NewGraphemes(domain)
	for graphemes.Next() {
		if columns+graphemes.Width() > width-1 {
			break
		}
		result.WriteString(graphemes.Str())
		columns += graphemes.Width()
	}
	return result.String() + "…"
}

func fitStatusLine(text string, width int) string {
	var line strings.Builder
	columns := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		if columns+graphemes.Width() > max(0, width-1) {
			break
		}
		line.WriteString(graphemes.Str())
		columns += graphemes.Width()
	}
	return line.String()
}
