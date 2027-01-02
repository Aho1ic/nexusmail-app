package mail

import (
	"strings"
	"testing"
	"time"
)

func dropped(body string) string { return DropTrackers(sanitizeHTML(body)) }

const trackerTag = `<img data-nexusmail-tracker="">`

func TestCountingPicturesAreTakenOut(t *testing.T) {
	for name, picture := range map[string]string{
		"a dot":                        `<img src="https://a.example/o.gif" width="1" height="1" alt="open me">`,
		"a dot with its unit":          `<img src="https://a.example/o.gif" width="1px" height="1px">`,
		"written in other ways":        `<img src="https://a.example/o.gif" width=" 1.0 " height="1PX;">`,
		"hidden by its visibility":     `<img src="https://a.example/o.gif" style="visibility:hidden">`,
		"a dot in its style":           `<img src="https://a.example/o.gif" style="width:1px;height:1px">`,
		"the style before attributes":  `<img src="https://a.example/o.gif" width="600" height="300" style="width:1px;height:1px">`,
		"two points":                   `<img src="https://a.example/o.gif" width="2" height="2">`,
		"important":                    `<img src="https://a.example/o.gif" style="height:1px !important;width:1px !important;border-width:0 !important">`,
		"no height":                    `<img src="https://a.example/o.gif" height="0">`,
		"no width at all":              `<img src="https://a.example/o.gif" style="width:0%">`,
		"hidden":                       `<img src="https://a.example/o.gif" style="display:none">`,
		"hidden, and a dot one way":    `<img src="https://a.example/o.gif" width="1" style="display:none">`,
		"not to be seen through":       `<img src="https://a.example/o.gif" style="opacity:0.0">`,
		"SES, without a size":          `<img src="https://x1y2.r.eu-west-1.awstrack.me/I0/0102/abc=1" alt="">`,
		"Mandrill, without a size":     `<img src="https://mandrillapp.com/track/open.php?u=1&amp;id=2">`,
		"Meta, without a size":         `<img src="https://www.facebook.com/tr?id=1&amp;ev=PageView&amp;noscript=1">`,
		"an address without a scheme":  `<img src="//mandrillapp.com/track/open.php?u=1" width="600">`,
		"written with a browser's eye": "<img src=\"https:\\\\www.facebook.com\\tr?id=1\">",
	} {
		page := dropped("<p>Words</p>" + picture + "<p>More</p>")
		if page != "<p>Words</p>"+trackerTag+"<p>More</p>" {
			t.Errorf("%s: %q", name, page)
		}
		// Not even with pictures shown: nothing is left to ask for.
		if shown := ReaderHTML(page, true); strings.Contains(shown, "example") || strings.Contains(shown, "http") || strings.Count(shown, trackerTag) != 1 {
			t.Errorf("%s, with pictures: %q", name, shown)
		}
	}
}

func TestPicturesThatAreSeenStay(t *testing.T) {
	for name, picture := range map[string]string{
		"a line":                    `<img src="https://a.example/line.gif" width="600" height="1">`,
		"a spacer":                  `<img src="https://a.example/s.gif" width="1" height="20">`,
		"a size with its unit":      `<img src="https://a.example/b.png" width="600px" height="20px">`,
		"seen after all":            `<img src="https://a.example/b.png" style="visibility:hidden;visibility:visible">`,
		"without a size":            `<img src="https://a.example/b.png">`,
		"a share of the width":      `<img src="https://a.example/b.png" width="100%" style="height:auto">`,
		"one and a half times":      `<img src="https://a.example/b.png" style="width:1.5em;height:2em">`,
		"nonsense":                  `<img src="https://a.example/b.png" width="-1" height="-1">`,
		"shown after all":           `<img src="https://a.example/b.png" style="display:none;display:block">`,
		"half to be seen through":   `<img src="https://a.example/b.png" style="opacity:0.5">`,
		"another page of a tracker": `<img src="https://www.facebook.com/translate.png">`,
		"a name that ends like it":  `<img src="https://notmandrillapp.com/track/open.php">`,
		"in the letter itself":      `<img src="cid:dot" width="1" height="1">`,
		"in the page itself":        `<img src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" width="1" height="1">`,
		"inside the network":        `<img src="http://192.168.1.1/o.gif" width="1" height="1">`,
	} {
		cleaned := sanitizeHTML("<p>Words</p>" + picture)
		if page := DropTrackers(cleaned); page != cleaned {
			t.Errorf("%s: %q became %q", name, cleaned, page)
		}
	}
	// The rest of the page is copied byte for byte.
	cleaned := sanitizeHTML(`<table><tr><td style="color:#333">A &amp; B &lt;img&gt;<br/>` + `<img src="https://a.example/o.gif" width=1 height=1>` + `</td></tr></table>`)
	if want := strings.Replace(cleaned, `<img data-nexusmail-remote-src="https://a.example/o.gif" width="1" height="1">`, trackerTag, 1); DropTrackers(cleaned) != want || want == cleaned {
		t.Errorf("%q", DropTrackers(cleaned))
	}
}

// A letter can count who opened it by the picture behind a box as well, which "show pictures" would fetch.
func TestCountingBackgroundsAreTakenOut(t *testing.T) {
	const open = `background:url('https://a.example/open?id=1')`
	for name, box := range map[string]string{
		"a dot":                    `<div style="width:1px;height:1px;` + open + `"></div>`,
		"a dot with words":         `<div style="width:1px;height:1px;` + open + `">x</div>`,
		"no height":                `<div style="height:0;` + open + `">x</div>`,
		"an empty box":             `<div style="` + open + `"></div>`,
		"an empty line":            `<p style="background-image:url(https://a.example/open?id=1)"></p>`,
		"an empty span":            `<span style="` + open + `;color:red"></span>`,
		"an empty cell of a dot":   `<table><tr><td width="1" height="1" style="` + open + `"></td></tr></table>`,
		"SES behind a seen box":    `<div style="height:200px;background:url('https://x1y2.r.eu-west-1.awstrack.me/I0/0102/abc=1')">Words</div>`,
		"Mandrill behind a cell":   `<table><tr><td style="background:url('https://mandrillapp.com/track/open.php?u=1')">Words</td></tr></table>`,
		"Mandrill behind a table":  `<table style="background:url('https://mandrillapp.com/track/open.php?u=1')"><tr><td>Words</td></tr></table>`,
		"the attribute of a table": `<table background="https://mandrillapp.com/track/open.php?u=1"><tr><td>Words</td></tr></table>`,
	} {
		page := dropped("<p>Before</p>" + box + "<p>After</p>")
		if strings.Contains(page, "http") || strings.Contains(page, remoteBackgroundAttribute) || strings.Count(page, trackerTag) != 1 {
			t.Errorf("%s: %q", name, page)
		}
		if shown := ReaderHTML(page, true); strings.Contains(shown, "http") {
			t.Errorf("%s, with pictures: %q", name, shown)
		}
	}
}

func TestBackgroundsThatAreSeenStay(t *testing.T) {
	const picture = `background:url('https://a.example/b.png')`
	for name, box := range map[string]string{
		"behind words":               `<div style="` + picture + `">Words</div>`,
		"with a height":              `<div style="height:200px;` + picture + `"></div>`,
		"with a shape of its own":    `<div style="height:0;padding-bottom:55%;` + picture + `"></div>`,
		"with a padding":             `<div style="padding:40px;` + picture + `"></div>`,
		"a cell that grows":          `<table><tr><td width="1" height="1" style="` + picture + `">Words</td></tr></table>`,
		"an empty cell in a row":     `<table><tr><td width="40" style="` + picture + `"></td><td>Words</td></tr></table>`,
		"a table that says no size":  `<table height="0" style="` + picture + `"><tr><td>Words</td></tr></table>`,
		"a box that is laid out":     `<div style="display:inline-block;width:20px;` + picture + `"></div>`,
		"with something else in it":  `<div style="` + picture + `"><br></div>`,
		"a picture in the letter":    `<div style="width:1px;height:1px;background:url(cid:dot)"></div>`,
		"another page of a tracker":  `<div style="background:url('https://www.facebook.com/translate.png')">Words</div>`,
		"a picture beside a picture": `<img src="https://a.example/b.png" width="600" height="200"><div style="` + picture + `">Words</div>`,
	} {
		cleaned := sanitizeHTML(box)
		if page := DropTrackers(cleaned); page != cleaned {
			t.Errorf("%s: %q became %q", name, cleaned, page)
		}
	}
	// Of two pictures the one that is seen stays.
	page := dropped(`<div style="background:url('https://a.example/b.png'),url('https://mandrillapp.com/track/open.php?u=1')">Words</div>`)
	if !strings.Contains(page, `data-nexusmail-remote-style-bg="https://a.example/b.png"`) || strings.Contains(page, "mandrill") || strings.Count(page, trackerTag) != 1 {
		t.Errorf("%q", page)
	}
	// What is hidden is never seen: its picture goes, and is not counted.
	page = dropped(`<div style="display:none;background:url('https://a.example/phone.png')">Sale</div>`)
	if strings.Contains(page, "a.example") || strings.Contains(page, trackerAttribute) || !strings.Contains(page, "Sale") {
		t.Errorf("%q", page)
	}
}

// The number the person reads is of trackers. A banner for small screens is hidden here for good: it goes, and is not one.
func TestAHiddenBannerIsNotCountedAndNotFetched(t *testing.T) {
	page := dropped(`<p>Words</p><img src="https://a.example/phone.png" alt="Sale" width="320" height="200" style="display:none">`)
	if strings.Contains(page, trackerAttribute) || strings.Contains(page, "a.example") || !strings.Contains(page, `alt="Sale"`) {
		t.Errorf("%q", page)
	}
}

func TestASenderCannotWriteTheTrackerMark(t *testing.T) {
	for _, body := range []string{
		`<img data-nexusmail-tracker="" src="https://a.example/b.png">`,
		`<div data-nexusmail-tracker>x</div>`,
		`<p>&lt;img data-nexusmail-tracker=&quot;&quot;&gt;</p>`,
		`<img src="https://a.example/b.png" alt='<img data-nexusmail-tracker="">'>`,
		`<a href="https://a.example/" title='<img data-nexusmail-tracker="">'>x</a>`,
	} {
		if page := dropped(body); strings.Contains(page, `<img data-nexusmail-tracker=""`) {
			t.Errorf("%q", page)
		}
	}
}

// Temporary mail and the self-hosted server store what the cleaner makes, and nothing there may lose an address.
func TestTheCleanerKeepsTheAddressOfADot(t *testing.T) {
	if cleaned := sanitizeHTML(`<img src="https://a.example/o.gif" width="1" height="1">`); !strings.Contains(cleaned, `data-nexusmail-remote-src="https://a.example/o.gif"`) {
		t.Errorf("%q", cleaned)
	}
}

func TestDropTrackersIsLinear(t *testing.T) {
	page := strings.Repeat(`<div data-nexusmail-remote-style-bg="https://a.example/o.gif"></div><img data-nexusmail-remote-src="https://a.example/o.gif" width="1" height="1"><img data-nexusmail-remote-src="https://a.example/b.png" style="display:none;opacity:0">`, 20_000)
	start := time.Now()
	if got := strings.Count(DropTrackers(page), trackerTag); got != 60_000 {
		t.Errorf("%d trackers", got)
	}
	if elapsed := time.Since(start); elapsed >= tooSlow {
		t.Errorf("took %v", elapsed)
	}
}
