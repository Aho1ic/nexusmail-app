package mail

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

var wayZone = time.FixedZone("", 8*3600)
var waySent = time.Date(2026, 12, 20, 10, 0, 0, 0, wayZone)

func detected(subject, from, text string) []Way {
	return DetectWays(subject, from, text, "", waySent, nil)
}

func one(t *testing.T, ways []Way) Way {
	t.Helper()
	if len(ways) != 1 {
		t.Fatalf("found %d, want one: %#v", len(ways), ways)
	}
	return ways[0]
}

func TestDetectWaysReadsATicket(t *testing.T) {
	way := one(t, detected("您的机票已出票", "ticket@ceair.com", `尊敬的旅客：
您预订的航班已出票。
航班 MU 523
2026-12-30
上海浦东 T1 09:35
东京羽田 13:20
座位 32A
行李额 23 公斤
订单号 K7Q2XM`))
	want := Way{
		Kind: "flight", Key: "flight:MU523:2026-12-30", State: "booked", Reference: "K7Q2XM", Carrier: "东方航空", Number: "MU 523",
		From: WayStop{Code: "PVG", Name: "上海浦东", Time: "2026-12-30T09:35", Zone: "Asia/Shanghai", Terminal: "T1"},
		To:   WayStop{Code: "HND", Name: "东京羽田", Time: "2026-12-30T13:20", Zone: "Asia/Tokyo"}, Seats: []string{"32A"}, Baggage: "23 kg",
	}
	if !reflect.DeepEqual(way, want) {
		t.Fatalf("got %#v\nwant %#v", way, want)
	}
	// Two legs and a night in between, in English.
	ways := detected("Your booking is confirmed", "no-reply@singaporeair.com", `Booking reference: AB12CD
Flight SQ 833  30 Dec 2026  Shanghai Pudong (PVG) 17:20 Singapore (SIN) 22:45
Flight SQ 306  31 Dec 2026  Singapore (SIN) 23:30 London Heathrow (LHR) 05:55 (+1)`)
	if len(ways) != 2 || ways[0].Key != "flight:SQ833:2026-12-30" || ways[1].To.Time != "2027-01-01T05:55" || ways[1].To.Code != "LHR" || ways[0].From.Name != "Shanghai Pudong" || ways[1].From.Time != "2026-12-31T23:30" {
		t.Fatalf("got %#v", ways)
	}
}

// The moment a ticket was bought is not when it leaves, and an hour on the next day is said in more than one way.
func TestDetectWaysTellsTheFlightsOwnHours(t *testing.T) {
	for name, test := range map[string]struct{ text, leaves, arrives string }{
		"bought before the number":        {"您已于2026-12-30 10:22成功出票，订单号 K7Q2XM，航班 MU5101 2026-12-31 08:00 上海虹桥 北京首都 10:20", "2026-12-31T08:00", "2026-12-31T10:20"},
		"bought the same day":             {"您已于2026-12-30 10:22成功出票，订单号 K7Q2XM，航班 MU5101 2026-12-30 20:00 上海虹桥 北京首都 22:20", "2026-12-30T20:00", "2026-12-30T22:20"},
		"the day before the number":       {"已出票 订单号 K7Q2XM 2026-12-30 航班 MU5101 08:00 上海虹桥 北京首都 10:20", "2026-12-30T08:00", "2026-12-30T10:20"},
		"an hour on each side of it":      {"已出票 订单号 K7Q2XM 2026-12-30 上海虹桥 08:00 航班 MU5101 北京首都 10:20", "2026-12-30T08:00", "2026-12-30T10:20"},
		"the next day before the hour":    {"已出票 订单号 K7Q2XM 航班 MU5101 2026-12-30 23:05 上海虹桥 北京首都 次日02:35", "2026-12-30T23:05", "2026-12-31T02:35"},
		"the next day behind it, in arcs": {"已出票 订单号 K7Q2XM 航班 MU5101 2026-12-30 23:05 上海虹桥 北京首都 02:35（次日）", "2026-12-30T23:05", "2026-12-31T02:35"},
	} {
		ways := detected("已出票", "ticket@ceair.com", test.text)
		if len(ways) != 1 || ways[0].From.Time != test.leaves || ways[0].To.Time != test.arrives || ways[0].Key != "flight:MU5101:"+test.leaves[:10] {
			t.Errorf("%s: %#v", name, ways)
		}
	}
}

func TestDetectWaysReadsATrain(t *testing.T) {
	text := "王某先生/女士：您好！您于2026年12月20日在中国铁路客户服务中心网站(12306.cn) 成功购买了2张车票，订单号码 E123456789 。\n" +
		"1.王某，2027年01月03日09:00开，北京南-上海虹桥，G5次列车，10车12A号，二等座，票价553.0元，检票口A12，电子客票。\n" +
		"2.李某，2027年01月03日09:00开，北京南-上海虹桥，G5次列车，10车12B号，二等座，票价553.0元，检票口A12，电子客票。"
	way := one(t, detected("网上购票系统-用户支付通知", "12306@rails.com.cn", text))
	want := Way{
		Kind: "train", Key: "train:G5:2027-01-03:北京南", State: "booked", Reference: "E123456789", Number: "G5",
		From: WayStop{Name: "北京南", Time: "2027-01-03T09:00", Zone: "Asia/Shanghai", Gate: "A12"}, To: WayStop{Name: "上海虹桥", Zone: "Asia/Shanghai"},
		Seats: []string{"10车12A号", "10车12B号"},
	}
	if !reflect.DeepEqual(way, want) {
		t.Fatalf("got %#v\nwant %#v", way, want)
	}
	back := one(t, detected("网上购票系统-退票通知", "12306@rails.com.cn", strings.Replace(text, "成功购买了2张车票", "退票成功", 1)))
	if back.State != "cancelled" || back.Key != way.Key {
		t.Fatalf("got %#v", back)
	}
}

func TestDetectWaysReadsAStay(t *testing.T) {
	way := one(t, detected("预订成功", "hotel@ctrip.com", "酒店名称：银座某酒店\n入住：2026年12月30日 15:00\n离店：2027-01-02\n预订编号：1128993344\n可免费取消"))
	if way.Kind != "hotel" || way.Title != "银座某酒店" || way.From.Time != "2026-12-30T15:00" || way.To.Time != "2027-01-02" || way.State != "booked" {
		t.Fatalf("got %#v", way)
	}
	way = one(t, detected("Your booking is confirmed at Hotel Gracery", "noreply@booking.com", "Confirmation number: 4123.998.221\nCheck-in\nWednesday, December 30, 2026 (from 15:00)\nCheck-out\nSaturday, January 2, 2027 (until 11:00)"))
	if way.Title != "Hotel Gracery" || way.Reference != "4123.998.221" || way.To.Time != "2027-01-02T11:00" {
		t.Fatalf("got %#v", way)
	}
}

func TestDetectWaysReadsParcels(t *testing.T) {
	for _, test := range []struct{ subject, from, text, state, title, number, expected, key string }{
		{"您的快件正在派送", "notice@sf-express.com", "运单号 SF1234567890123，预计今天 18:00 前送达", "delivering", "", "SF1234567890123", "2026-12-20T18:00", "parcel:SF1234567890123"},
		{"订单已发货", "order@jd.com", "您的订单 288899001122 已发货。商品：雨衣\n京东快递 JD0123456789012，预计后天送达。签收后请评价。", "shipped", "雨衣", "JD0123456789012", "2026-12-22", "parcel:jd.com:288899001122"},
		{`Shipped: "2 notebooks"`, "shipment-tracking@amazon.co.jp", "Order # 249-1234567-1234567\nArriving December 23", "shipped", "notebooks × 2", "", "2026-12-23", "parcel:amazon.co.jp:249-1234567-1234567"},
		{"Your package has been delivered", "auto@ups.com", "Tracking number 1Z999AA10123456784", "delivered", "", "1Z999AA10123456784", "", "parcel:1Z999AA10123456784"},
		{"快件签收通知", "service@zto.com", "快递单号：78123456789012 已签收", "delivered", "", "78123456789012", "", "parcel:78123456789012"},
	} {
		way := one(t, detected(test.subject, test.from, test.text))
		if way.State != test.state || way.Title != test.title || way.Number != test.number || way.To.Time != test.expected || way.Key != test.key {
			t.Errorf("%s: got %#v", test.subject, way)
		}
	}
}

// What must stay without a card.
func TestDetectWaysPassesBy(t *testing.T) {
	ticket := "航班 MU 523 2026-12-30 上海浦东 09:35 东京羽田 13:20 订单号 K7Q2XM 已出票"
	for name, mail := range map[string][3]string{
		"a price":                         {"MU523 上海-东京 ¥899起 立即抢购", "news@ceair.com", ticket},
		"somebody else's ticket":          {"我的机票", "friend@example.com", ticket},
		"no booking code":                 {"航班已出票", "news@ceair.com", "航班 MU 523 2026-12-30 上海浦东 09:35 东京羽田 13:20 已出票"},
		"no word that it is done":         {"行程提醒", "news@ceair.com", "航班 MU 523 2026-12-30 上海浦东 09:35 东京羽田 13:20 订单号 K7Q2XM"},
		"three places":                    {"已出票", "news@ceair.com", ticket + " 大阪关西"},
		"miles of flights that were":      {"里程账单 已出票", "news@ceair.com", "确认号 K7Q2XM 航班 MU523 2026-10-01 MU524 2026-10-08 上海浦东 东京羽田 10:00"},
		"far away":                        {"已出票", "news@ceair.com", strings.Replace(ticket, "2026", "2029", 1)},
		"over":                            {"已出票", "news@ceair.com", strings.Replace(ticket, "2026-12-30", "2026-11-30", 1)},
		"seats for sale":                  {"春运车票开售", "12306@rails.com.cn", "G5次 北京南-上海虹桥 余票充足"},
		"a hotel to look at":              {"热门酒店 预订确认", "news@ctrip.com", "酒店：某某 入住 12月30日 离店 1月2日 ¥399"},
		"an order that is only paid":      {"付款成功", "order@jd.com", "订单 288899001122 即将发货"},
		"a number that is none":           {"Your package has been delivered", "auto@ups.com", "Tracking number 1Z999AA10123456785"},
		"a telephone":                     {"已发货", "a@taobao.com", "联系电话 13800138000"},
		"which day is 03/04, nobody says": {"已出票", "news@ceair.com", strings.Replace(ticket, "2026-12-30", "03/04/2027", 1)},
	} {
		if ways := detected(mail[0], mail[1], mail[2]); len(ways) != 0 {
			t.Errorf("%s: %#v", name, ways)
		}
	}
	// A ticket in the history under an answer is somebody else's news.
	if ways := detected("Re: 已出票", "service@ctrip.com", "好的\n\n> "+ticket); len(ways) != 0 {
		t.Errorf("quoted: %#v", ways)
	}
}

func TestDetectWaysReadsDaysFromTheMailsOwnDay(t *testing.T) {
	text := "航班 MU 523 1月3日 上海浦东 09:35 东京羽田 13:20 订单号 K7Q2XM 已出票"
	if way := one(t, detected("已出票", "a@ceair.com", text)); way.From.Time != "2027-01-03T09:35" {
		t.Fatalf("got %#v", way)
	}
	// Late in the evening there it is another day than in UTC.
	late := time.Date(2026, 12, 20, 0, 30, 0, 0, wayZone)
	ways := DetectWays("已发货", "a@sf-express.com", "运单号 SF1234567890123 预计明天送达", "", late, nil)
	if way := one(t, ways); way.To.Time != "2026-12-21" {
		t.Fatalf("got %#v", way)
	}
}

const markedFlight = `<html><head><script type="application/ld+json">
{"@context":"http://schema.org","@type":"FlightReservation","reservationNumber":"RXJ34P","reservationStatus":"http://schema.org/ReservationConfirmed",
"reservationFor":{"@type":"Flight","flightNumber":"110","airline":{"@type":"Airline","name":"United","iataCode":"UA"},
"departureAirport":{"@type":"Airport","name":"San Francisco Airport","iataCode":"SFO"},"departureTime":"2027-03-04T20:15:00-08:00","departureTerminal":"3",
"arrivalAirport":{"@type":"Airport","name":"John F. Kennedy International Airport","iataCode":"JFK"},"arrivalTime":"2027-03-05T06:30:00-05:00"}}
</script></head><body><p>Thank you.</p></body></html>`

func TestDetectWaysReadsMarkup(t *testing.T) {
	marked := markedUp(markedFlight)
	way := one(t, DetectWays("Your trip", "hello@anyone.example", "", "", waySent, marked))
	if way.Key != "flight:UA110:2027-03-04" || way.From.Code != "SFO" || way.From.Terminal != "3" || way.From.Offset == nil || *way.From.Offset != -480 ||
		way.To.Time != "2027-03-05T06:30" || way.To.Zone != "America/New_York" {
		t.Fatalf("got %#v", way)
	}
	page := `<div itemscope itemtype="http://schema.org/ParcelDelivery">
<div itemprop="carrier" itemscope itemtype="http://schema.org/Organization"><meta itemprop="name" content="FedEx"/></div>
<div itemprop="itemShipped" itemscope itemtype="http://schema.org/Product"><span itemprop="name">Google Chromecast</span></div>
<meta itemprop="trackingNumber" content="3453291231"/><link itemprop="expectedArrivalUntil" content="2026-12-24T12:00:00-08:00"/>
<div itemprop="partOfOrder" itemscope itemtype="http://schema.org/Order"><meta itemprop="orderNumber" content="176057"/></div></div>`
	way = one(t, DetectWays("", "a@shop.example", "", "", waySent, markedUp(page)))
	if way.Title != "Google Chromecast" || way.Carrier != "FedEx" || way.Reference != "176057" || way.State != "shipped" || way.To.Time != "2026-12-24T12:00" {
		t.Fatalf("got %#v", way)
	}
	if way = one(t, DetectWays("您的快件正在派送", "a@shop.example", "", "", waySent, markedUp(page))); way.State != "delivering" {
		t.Fatalf("got %#v", way)
	}
	// The markup never reaches the page that is shown, and the parser hands it on.
	parsed, err := Parse(strings.NewReader("From: a@b.example\r\nSubject: s\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + markedFlight))
	if err != nil || len(parsed.Marked) != 1 || strings.Contains(parsed.HTML, "RXJ34P") {
		t.Fatalf("%v, %d items, %s", err, len(parsed.Marked), parsed.HTML)
	}
}

func TestMarkedUpIsBounded(t *testing.T) {
	for name, page := range map[string]string{
		"nothing": "<p>hello</p>", "broken": `<script type="application/ld+json">{"@context":"schema.org",</script>`,
		"deep":   `<script type="application/ld+json">` + strings.Repeat(`{"a":`, 50) + `"schema.org"` + strings.Repeat("}", 50) + `</script>`,
		"large":  `<script type="application/ld+json">{"@context":"schema.org","@type":"Order","x":"` + strings.Repeat("x", 300<<10) + `"}</script>`,
		"others": `<script type="application/ld+json">{"@context":"schema.org","@type":"NewsArticle"}</script>`,
	} {
		if items := markedUp(page); len(items) != 0 {
			t.Errorf("%s: %d items", name, len(items))
		}
	}
	if items := markedUp(strings.Repeat(`<div itemscope itemtype="http://schema.org/Order"><meta itemprop="orderNumber" content="1"></div>`, 500)); len(items) > maxMarkupItems {
		t.Errorf("%d items", len(items))
	}
}

// A page of a megabyte takes no longer than its size asks for.
func TestDetectWaysIsLinear(t *testing.T) {
	text := "已出票 订单号 K7Q2XM " + strings.Repeat("航班 MU 523 上海浦东 09:35 12月30日 ", 40_000)
	start := time.Now()
	detected("已出票", "a@ceair.com", text)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("took %s", took)
	}
}
