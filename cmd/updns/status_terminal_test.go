package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/resolver"
	"github.com/garinasset/updns/server"
	"github.com/miekg/dns"
	"github.com/rivo/uniseg"
)

func TestUnavailableStatusFrame(t *testing.T) {
	err := fmt.Errorf("read status response: %w", errors.New("connection lost\x1b[31m"))
	for _, width := range []int{45, 80} {
		frame, offset, _, last, region := unavailableStatusFrame(err, width, 8)
		for _, want := range []string{"SERVICE", "Unavailable", "connection lost", "Cache", "Ranking", "Retrying every 1s"} {
			if !strings.Contains(frame, want) {
				t.Errorf("width %d: missing %q in %s", width, want, frame)
			}
		}
		if strings.Contains(frame, "\x1b[31m") || offset != 0 || last != 0 || region != (statusRegion{}) {
			t.Errorf("width %d: unsafe or scrollable unavailable frame: %s", width, frame)
		}
	}
	frame, _, _, _, _ := unavailableStatusFrame(err, 20, 7)
	if !strings.Contains(frame, "Terminal too small") {
		t.Fatalf("missing small terminal notice: %s", frame)
	}
}

func TestStatusFrameScrollsAndClampsAfterRefresh(t *testing.T) {
	status := &server.ServiceStatus{Port: 53, CacheEnabled: true, CacheSize: 64, CacheTypes: []uint16{dns.TypeA}}
	status.Sockets = &resolver.UpstreamSockets{DoH: 3}
	status.InFlight = &resolver.UpstreamQueries{UDP: 4, DoH: 8}
	for i := 0; i < 30; i++ {
		status.Ranking = append(status.Ranking, cache.EntryStatus{
			Domain: fmt.Sprintf("host-%02d.example.", i), QueryType: dns.TypeA, HitCount: 30 - i,
		})
	}
	status.Entries = len(status.Ranking)
	frame, offset, page, last, region := statusFrame(status, 80, 20, 0)
	if offset != 0 || page < 1 || last < 1 || !strings.Contains(frame, "host-00.example.") ||
		strings.Contains(frame, "host-29.example.") || !strings.Contains(frame, "█│") ||
		!strings.Contains(frame, "╭─ SERVICE") || !strings.Contains(frame, "Sockets      : UDP 0 / TCP 0 / DoT 0 / DoH 3") ||
		!strings.Contains(frame, "In-Flight    : UDP 4 / TCP 0 / DoT 0 / DoH 8") ||
		!strings.Contains(frame, "╭─ CACHE HIT RANKING") ||
		region.top >= region.bottom {
		t.Fatalf("unexpected first frame: offset=%d page=%d max=%d\n%s", offset, page, last, frame)
	}
	frame, offset, _, _, _ = statusFrame(status, 80, 20, last)
	if offset != last || !strings.Contains(frame, "host-29.example.") || strings.Contains(frame, "host-00.example.") {
		t.Fatalf("unexpected last frame: offset=%d\n%s", offset, frame)
	}
	status.Ranking = status.Ranking[:1]
	status.Entries = 1
	_, offset, _, last, _ = statusFrame(status, 80, 20, 999)
	if offset != 0 || last != 0 {
		t.Fatalf("scroll position not clamped after refresh: offset=%d max=%d", offset, last)
	}
}

func TestStatusFrameSmallTerminalAndLongDomain(t *testing.T) {
	status := &server.ServiceStatus{Port: 53, Entries: 1, Ranking: []cache.EntryStatus{{
		Domain: "a-very-long-hostname-that-must-not-be-truncated.example.", QueryType: dns.TypeHTTPS,
	}}}
	frame, _, _, _, _ := statusFrame(status, 80, 24, 0)
	if strings.Contains(frame, status.Ranking[0].Domain) || !strings.Contains(frame, "a-very-long-hostname") || !strings.Contains(frame, "…") {
		t.Fatalf("long domain was not truncated: %s", frame)
	}
	frame, _, _, _, _ = statusFrame(status, 12, 4, 0)
	if !strings.Contains(frame, "Terminal") {
		t.Fatalf("small terminal has no resize notice: %s", frame)
	}
}

func TestStatusFrameRendersVisibleEntries(t *testing.T) {
	status := &server.ServiceStatus{Port: 53}
	for i := 0; i < 40; i++ {
		status.Ranking = append(status.Ranking, cache.EntryStatus{
			Domain: fmt.Sprintf("host-%02d.example.", i), QueryType: dns.TypeA, HitCount: 40 - i,
		})
	}
	status.Ranking[10] = cache.EntryStatus{
		Domain: "例子.example.\x1b[31m", QueryType: dns.TypeAAAA, HitCount: 30,
		EDNS: true, DNSSEC: true, Profile: "EDNS+DO#1",
	}
	frame, offset, page, last, _ := statusFrame(status, 80, 24, 10)
	if offset != 10 || page < 2 || last != len(status.Ranking)-page ||
		!strings.Contains(frame, "例子.example.") || !strings.Contains(frame, "AAAA") ||
		!strings.Contains(frame, "EDNS+DO#1") ||
		strings.Contains(frame, "\x1b[31m") || !strings.Contains(frame, "host-11.example.") ||
		strings.Contains(frame, "host-09.example.") || strings.Contains(frame, fmt.Sprintf("host-%02d.example.", offset+page)) {
		t.Fatalf("unexpected visible entries: offset=%d page=%d max=%d\n%s", offset, page, last, frame)
	}
	frame, offset, _, last, _ = statusFrame(&server.ServiceStatus{}, 80, 24, 10)
	if offset != 0 || last != 0 || !strings.Contains(frame, "(none)") || strings.Contains(frame, "█│") {
		t.Fatalf("unexpected empty ranking: offset=%d max=%d\n%s", offset, last, frame)
	}
}

func TestStatusRankingColumnsAdaptToTerminalWidth(t *testing.T) {
	domain := "a-very-long-hostname.例子-example.test."
	for _, width := range []int{58, 77, 117} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			hitWidth := uniseg.StringWidth(fmt.Sprint(math.MaxInt))
			header := statusRankingRow(width, "DOMAIN", "TYPE", "PROFILE", "HIT COUNT", rankingProfileWidth, hitWidth)
			row := statusRankingRow(width, domain, "NSEC3PARAM", "EDNS+DO#2048", fmt.Sprint(math.MaxInt), rankingProfileWidth, hitWidth)
			if uniseg.StringWidth(header) != width || uniseg.StringWidth(row) != width {
				t.Fatalf("columns exceed or underfill width %d: %q / %q", width, header, row)
			}
			typeColumn := width - rankingTypeWidth - rankingColumnGap*2 - rankingProfileWidth - hitWidth
			profileColumn := width - rankingProfileWidth - rankingColumnGap - hitWidth
			hitColumn := width - hitWidth
			if uniseg.StringWidth(header[:strings.Index(header, "TYPE")]) != typeColumn ||
				uniseg.StringWidth(row[:strings.Index(row, "NSEC3PARAM")]) != typeColumn ||
				uniseg.StringWidth(header[:strings.Index(header, "PROFILE")]) != profileColumn ||
				uniseg.StringWidth(row[:strings.Index(row, "EDNS+DO#2048")]) != profileColumn ||
				uniseg.StringWidth(row[:strings.Index(row, fmt.Sprint(math.MaxInt))]) != hitColumn {
				t.Fatalf("columns are not aligned: %q / %q", header, row)
			}
			if profileColumn-(typeColumn+rankingTypeWidth) != rankingColumnGap ||
				hitColumn-(profileColumn+rankingProfileWidth) != rankingColumnGap {
				t.Fatalf("PROFILE spacing is not equal on both sides: %q", header)
			}
			if width == 58 && !strings.Contains(row, "…") {
				t.Fatalf("narrow domain was not truncated: %q", row)
			}
			if width == 117 && !strings.Contains(row, domain) {
				t.Fatalf("wide domain was needlessly truncated: %q", row)
			}
		})
	}
	hitWidth := statusHitWidth([]cache.EntryStatus{{HitCount: 0}})
	header := statusRankingRow(80, "DOMAIN", "TYPE", "PROFILE", "HIT COUNT", rankingProfileWidth, hitWidth)
	profileColumn := 80 - rankingProfileWidth - rankingColumnGap - hitWidth
	hitColumn := 80 - hitWidth
	if uniseg.StringWidth(header[:strings.Index(header, "HIT COUNT")]) != hitColumn ||
		hitColumn-(profileColumn+rankingProfileWidth) != rankingColumnGap {
		t.Fatalf("single-digit hit count leaves extra space after PROFILE: %q", header)
	}
}

func TestCacheProfileLabelForNonEDNS(t *testing.T) {
	if got := cacheProfileLabel(cache.EntryStatus{}); got != "STD" {
		t.Fatalf("non-EDNS profile = %q, want STD", got)
	}
}

func TestStatusFrameRankingRightPadding(t *testing.T) {
	maxHitWidth := uniseg.StringWidth(fmt.Sprint(math.MaxInt))
	minWidth := uniseg.StringWidth(boxPrefix) + rankingMinDomainWidth + 1 + rankingTypeWidth + rankingColumnGap*2 + rankingProfileWidth + maxHitWidth + rankingRightPadding + 3
	for _, width := range []int{minWidth, 80} {
		for _, scrolling := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/scrolling=%t", width, scrolling), func(t *testing.T) {
				status := &server.ServiceStatus{Port: 53}
				count := 1
				if scrolling {
					count = 30
				}
				for i := 0; i < count; i++ {
					status.Ranking = append(status.Ranking, cache.EntryStatus{
						Domain: fmt.Sprintf("host-%02d.example.", i), QueryType: dns.TypeA, HitCount: math.MaxInt,
					})
				}
				frame, _, _, maxOffset, _ := statusFrame(status, width, 20, 0)
				if (maxOffset > 0) != scrolling {
					t.Fatalf("unexpected scroll state: maxOffset=%d", maxOffset)
				}
				bar := " "
				if scrolling {
					bar = "█"
				}
				if !strings.Contains(frame, "TYPE") || !strings.Contains(frame, "PROFILE") ||
					!strings.Contains(frame, "HIT COUNT   │") ||
					!strings.Contains(frame, fmt.Sprint(math.MaxInt)+"  "+bar+"│") {
					t.Fatalf("ranking lacks right padding: %s", frame)
				}
			})
		}
	}
	minEmptyWidth := uniseg.StringWidth(boxPrefix) + rankingMinDomainWidth + 1 + rankingTypeWidth + rankingColumnGap*2 + rankingProfileWidth + rankingHitWidth + rankingRightPadding + 3
	frame, _, _, _, _ := statusFrame(&server.ServiceStatus{}, minEmptyWidth-1, 20, 0)
	if !strings.Contains(frame, "Terminal too small") {
		t.Fatalf("missing minimum-width warning: %s", frame)
	}
}

func TestTruncateStatusDomainPreservesGraphemes(t *testing.T) {
	if got := truncateStatusDomain("e\u0301xample", 2); got != "e\u0301…" {
		t.Fatalf("combined grapheme split: %q", got)
	}
	if got := truncateStatusDomain("例子.example", 4); got != "例…" {
		t.Fatalf("wide grapheme not respected: %q", got)
	}
}

func TestReadStatusMouseEvents(t *testing.T) {
	events := make(chan statusInput, 5)
	readStatusKeys(strings.NewReader("\x1b[<65;40;15M\x1b[<0;78;16M\x1b[<32;78;18M\x1b[<0;78;18mq"), events, make(chan struct{}))
	for _, want := range []statusInput{
		{event: statusMouse, button: 65, x: 40, y: 15},
		{event: statusMouse, button: 0, x: 78, y: 16},
		{event: statusMouse, button: 32, x: 78, y: 18},
		{event: statusMouse, button: 0, x: 78, y: 18, release: true},
		{event: statusQuit},
	} {
		if got := <-events; got != want {
			t.Fatalf("input = %#v, want %#v", got, want)
		}
	}
}

func TestReadStatusKeys(t *testing.T) {
	events := make(chan statusInput, 5)
	done := make(chan struct{})
	readStatusKeys(bytes.NewBufferString("\x1b[A\x1b[B\x1b[5~\x1b[6~q"), events, done)
	for _, want := range []statusEvent{statusUp, statusDown, statusPageUp, statusPageDown, statusQuit} {
		if got := <-events; got.err != nil || got.event != want {
			t.Fatalf("input = %#v, want %v", got, want)
		}
	}
}

func TestReadStatusKeysReportsInputError(t *testing.T) {
	events := make(chan statusInput, 1)
	readStatusKeys(strings.NewReader(""), events, make(chan struct{}))
	if got := <-events; got.err != io.EOF {
		t.Fatalf("input error = %v, want EOF", got.err)
	}
}

func BenchmarkStatusFrame(b *testing.B) {
	for _, count := range []int{944, 2048, 8192} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			status := &server.ServiceStatus{Port: 53, CacheSize: count, Entries: count}
			for i := 0; i < count; i++ {
				status.Ranking = append(status.Ranking, cache.EntryStatus{
					Domain: fmt.Sprintf("host-%05d.example.", i), QueryType: dns.TypeA, HitCount: count - i,
				})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				statusFrame(status, 80, 24, count/2)
			}
		})
	}
}
