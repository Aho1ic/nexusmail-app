package mail

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Way is a flight, a train, a stay or a parcel that a confirmation speaks of.
//
// It is read on the device from the mail alone: nobody is asked about a flight or a tracking number. What a page says of itself (markedUp)
// comes first. Without that a mail must meet all of it: a sender who sells such things (waySenders), words that it is done, a booking code
// or a tracking number of the right form, and complete facts. An advertisement with a flight number and a price has no booking code. A card
// that is missing is a pity, and a wrong one is worse.
type Way struct {
	Kind string `json:"kind"` // flight, train, hotel, parcel
	// Key names the same journey or parcel in every mail about it.
	Key   string `json:"key"`
	State string `json:"state"` // booked, changed, cancelled; shipped, moving, delivering, delivered
	// Reference is the booking code or the order number.
	Reference string   `json:"reference,omitempty"`
	Carrier   string   `json:"carrier,omitempty"`
	Number    string   `json:"number,omitempty"`
	Title     string   `json:"title,omitempty"`
	From      WayStop  `json:"from"`
	To        WayStop  `json:"to"`
	Seats     []string `json:"seats,omitempty"`
	Baggage   string   `json:"baggage,omitempty"`
}

// WayStop is where and when. A stay begins with From and ends with To; a parcel is expected at To.
type WayStop struct {
	Code string `json:"code,omitempty"`
	Name string `json:"name,omitempty"`
	// Time is what the clock there shows, "2026-12-30T09:35", or a day alone.
	Time string `json:"time,omitempty"`
	// Zone is the IANA name of its time zone, and Offset the minutes from UTC where the mail says those.
	Zone     string `json:"zone,omitempty"`
	Offset   *int   `json:"offset,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Gate     string `json:"gate,omitempty"`
}

const (
	maxWays         = 8
	maxWayScanBytes = 64 << 10
	wayMinute       = "2006-01-02T15:04"
)

// DetectWays finds the journeys and parcels of a message. from is the sender's address and sent the time of its Date header, in the zone that
// has: "明天" and a date without a year are read from there.
func DetectWays(subject, from, text, htmlBody string, sent time.Time, marked []map[string]any) []Way {
	domain, kinds := wayKindsOf(from)
	var ways []Way
	for _, item := range marked {
		ways = append(ways, markedWay(item, domain, sent)...)
	}
	read := func() wayMail {
		fromHTML, fromText := textForCodes(subject, text, htmlBody)
		body := fromHTML
		if strings.TrimSpace(body) == "" {
			body = fromText
		}
		return wayMail{subject: plainWidth(subject), domain: domain, sent: sent, body: plainWidth(cutBytes(body, maxWayScanBytes))}
	}
	switch {
	case len(ways) == 0 && kinds != 0 && !wayAdvert.MatchString(subject):
		ways = read().read(kinds)
	case len(ways) == 1 && ways[0].Kind == "parcel" && ways[0].State == "shipped":
		// The marks have no word for "out for delivery", and few shops set the ones there are.
		if state := read().parcelState(); state != "" {
			ways[0].State = state
		}
	}
	// One mail names the same leg in its head and in its table.
	var once []Way
	for _, way := range ways {
		if len(once) < maxWays && !slices.ContainsFunc(once, func(other Way) bool { return other.Key == way.Key }) {
			once = append(once, way)
		}
	}
	return once
}

func cutBytes(text string, most int) string {
	if len(text) <= most {
		return text
	}
	for most > 0 && !utf8.RuneStart(text[most]) {
		most--
	}
	return text[:most]
}

// plainWidth writes full-width letters, digits and signs as the usual ones, and every blank as a space; lines stay.
func plainWidth(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r != '\n' && unicode.IsSpace(r), r == '\u200b':
			return ' '
		case r >= '\uff01' && r <= '\uff5e':
			return r - 0xfee0
		}
		return r
	}, text)
}

var (
	wayAdvert = regexp.MustCompile(`(?i)特价|促销|优惠|立减|低至|元起|[¥￥]\s*\d+\s*起|折扣|折起|抢购|秒杀|大促|会员日|里程兑换|推荐|攻略|降价|newsletter|\bdeals?\b|\bsale\b|\boffers?\b|% off|from \$|save up to|last chance|price (?:drop|alert)`)
	wayDone   = regexp.MustCompile(`出票成功|已(?:经)?(?:成功)?出票|购票成功|成功购买了|(?:预订|预定|支付|付款|下单)成功|(?:订单|预订)(?:已)?确认|(?i:\be-?ticket\b|\bbooking (?:is )?confirm(?:ed|ation)\b|\b(?:flight|trip|reservation|stay) (?:is )?confirmed\b|\bconfirmation\b)`)
	// Read in the subject and the beginning alone: the foot of a page says "免费取消".
	wayCancelled = regexp.MustCompile(`(?:退票|退订|取消)(?:成功|已完成)|已(?:成功)?(?:退票|取消|退订)|航班取消|(?i:(?:has been|was|is) cancell?ed|\bcancellation confirm)`)
	wayChanged   = regexp.MustCompile(`航班(?:号|时刻|时间)?(?:变更|变动|调整|延误)|改签成功|已(?:成功)?改签|(?i:schedule change|flight (?:has been )?(?:changed|delayed))`)
	wayReference = regexp.MustCompile(`(?i:订单号码?|订单编号|预订编号|预订号|确认号|订座记录(?:编号)?|记录编号|\bPNR|booking\s*(?:reference|code|number|no\.?|id)|confirmation\s*(?:code|number|no\.?)|reservation\s*(?:code|number|no\.?)|record\s+locator)\s*[:#]?\s*(?i:is\s+)?([A-Z0-9][A-Z0-9-]{4,19}|[0-9]{4}(?:\.[0-9]{3}){2})(?:[^A-Za-z0-9-]|$)`)
	sixCapitals  = regexp.MustCompile(`^[A-Z]{6}$`)
)

type wayMail struct {
	subject, domain, body string
	sent                  time.Time
}

func (m wayMail) read(kinds wayKind) []Way {
	head := m.subject + "\n" + cutBytes(m.body, 900)
	if kinds&wayParcel != 0 {
		return m.parcels(head)
	}
	state := "booked"
	switch {
	case wayCancelled.MatchString(head):
		state = "cancelled"
	case wayChanged.MatchString(head):
		state = "changed"
	case !wayDone.MatchString(m.subject) && !wayDone.MatchString(m.body):
		return nil
	}
	var ways []Way
	if kinds&wayTrain != 0 {
		ways = append(ways, m.trains(state)...)
	}
	if kinds&wayFlight != 0 && len(ways) == 0 {
		ways = append(ways, m.flights(state)...)
	}
	if kinds&wayHotel != 0 && len(ways) == 0 {
		ways = append(ways, m.stays(state)...)
	}
	return ways
}

// reference is the first booking code that is one: with a digit in it, or for a flight six capitals.
func (m wayMail) reference(isFlight bool) string {
	for _, match := range wayReference.FindAllStringSubmatch(m.subject+"\n"+m.body, 12) {
		code := strings.Trim(match[1], "-")
		if strings.ContainsAny(code, "0123456789") || isFlight && sixCapitals.MatchString(code) && code != "NUMBER" && code != "DETAIL" {
			return code
		}
	}
	return ""
}

// inTime is whether a journey can begin then: a ticket is not sold two years ahead, nor for last month.
func (m wayMail) inTime(start time.Time) bool {
	return !m.sent.IsZero() && start.After(m.sent.AddDate(0, 0, -2)) && start.Before(m.sent.AddDate(0, 0, 400))
}

// MARK: Days and hours

var (
	monthNames = map[string]time.Month{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}
	// A day in figures with the year first, a Chinese one with or without its year, and an English one with the month's name. 03/04/2027 is
	// two days, and is not read.
	wayDay   = regexp.MustCompile(`(20\d{2})\s*[年./-]\s*(\d{1,2})\s*[月./-]\s*(\d{1,2})|(\d{1,2})\s*月\s*(\d{1,2})\s*日|(?i:(\d{1,2})(?:st|nd|rd|th)?[\s-]+(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?,?[\s-]*(20\d{2})?|\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?\b(?:,?\s*(20\d{2}))?)`)
	wayClock = regexp.MustCompile(`(?:^|[^\d:.])([01]?\d|2[0-3])\s*:\s*([0-5]\d)(?:\s*([AaPp])\.?[Mm]\.?)?(?:\s*\(?\+\s*([12])\s*(?:天|日|days?)?\)?)?`)
)

// "次日 02:35" and "02:35（次日）".
var (
	wayNextDay      = regexp.MustCompile(`(?:次日|翌日|第二天)\s*$`)
	wayNextDayAfter = regexp.MustCompile(`^\s*[(（]?\s*(?:次日|翌日|第二天)`)
)

type foundDay struct {
	day        time.Time
	start, end int
}

// days finds every day a text names, at midnight UTC.
func (m wayMail) days(text string) []foundDay {
	var found []foundDay
	for _, at := range wayDay.FindAllStringSubmatchIndex(text, 40) {
		group := func(i int) string {
			if at[2*i] < 0 {
				return ""
			}
			return text[at[2*i]:at[2*i+1]]
		}
		number := func(i int) int { value, _ := strconv.Atoi(group(i)); return value }
		var year, month, day int
		switch {
		case group(1) != "":
			year, month, day = number(1), number(2), number(3)
		case group(4) != "":
			month, day = number(4), number(5)
		case group(7) != "":
			year, month, day = number(8), int(monthNames[strings.ToLower(group(7))]), number(6)
		default:
			year, month, day = number(11), int(monthNames[strings.ToLower(group(9))]), number(10)
		}
		if date, ok := m.day(year, month, day); ok {
			found = append(found, foundDay{date, at[0], at[1]})
		}
	}
	return found
}

func (m wayMail) day(year, month, day int) (time.Time, bool) {
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	years := []int{year}
	if year == 0 {
		if m.sent.IsZero() {
			return time.Time{}, false
		}
		years = []int{m.sent.Year() - 1, m.sent.Year(), m.sent.Year() + 1}
	}
	for _, year := range years {
		date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		if date.Day() != day {
			continue
		}
		if len(years) == 1 {
			return date, true
		}
		if sent := time.Date(m.sent.Year(), m.sent.Month(), m.sent.Day(), 0, 0, 0, 0, time.UTC); !date.Before(sent.AddDate(0, 0, -1)) && date.Before(sent.AddDate(0, 0, 330)) {
			return date, true
		}
	}
	return time.Time{}, false
}

type foundClock struct {
	minutes, later int
	start, end     int
}

// clocks finds the hours a text names, with "(+1)" for the day after.
func clocks(text string) []foundClock {
	var found []foundClock
	for _, at := range wayClock.FindAllStringSubmatchIndex(text, 40) {
		hour, _ := strconv.Atoi(text[at[2]:at[3]])
		minute, _ := strconv.Atoi(text[at[4]:at[5]])
		if at[6] >= 0 {
			if hour > 12 || hour == 0 {
				continue
			}
			hour %= 12
			if half := text[at[6]:at[7]]; half == "p" || half == "P" {
				hour += 12
			}
		}
		clock := foundClock{minutes: hour*60 + minute, start: at[2], end: at[1]}
		if at[8] >= 0 {
			clock.later = int(text[at[8]] - '0')
		} else if wayNextDay.MatchString(text[max(0, at[2]-12):at[2]]) || wayNextDayAfter.MatchString(text[at[1]:min(len(text), at[1]+16)]) {
			clock.later = 1
		}
		found = append(found, clock)
	}
	return found
}

func at(day time.Time, clock foundClock) time.Time {
	return day.AddDate(0, 0, clock.later).Add(time.Duration(clock.minutes) * time.Minute)
}

// MARK: Trains

var (
	// "2027年01月03日09:00开，北京南-上海虹桥，G5次列车，10车12A号"
	trainLeg  = regexp.MustCompile(`(20\d{2})\s*年\s*(\d{1,2})\s*月\s*(\d{1,2})\s*日\s*(\d{1,2})\s*:\s*(\d{2})\s*开\s*[,，]?\s*(\p{Han}{2,10})\s*[-—–－→至]+\s*(\p{Han}{2,10})\s*[,，]\s*([GDCZTKYSL]?\d{1,4})\s*次(?:列车)?(?:\s*[,，]\s*(\d{1,2}车\s*(?:\d{1,3}[A-F]?号?(?:[上中下]铺)?|无座)))?`)
	trainCode = regexp.MustCompile(`订单号码?\s*:?\s*(E[A-Z]?\d{8,10})(?:\D|$)`)
	trainGate = regexp.MustCompile(`检票口\s*:?\s*([0-9A-Z]{1,4})`)
)

func (m wayMail) trains(state string) []Way {
	code := ""
	if match := trainCode.FindStringSubmatch(m.subject + "\n" + m.body); match != nil {
		code = match[1]
	} else if m.domain != "12306.cn" && m.domain != "rails.com.cn" {
		code = m.reference(false)
	}
	if code == "" {
		return nil
	}
	var ways []Way
	legs := trainLeg.FindAllStringSubmatchIndex(m.body, 40)
	for i, leg := range legs {
		group := func(n int) string {
			if leg[2*n] < 0 {
				return ""
			}
			return m.body[leg[2*n]:leg[2*n+1]]
		}
		number := func(n int) int { value, _ := strconv.Atoi(group(n)); return value }
		day, ok := m.day(number(1), number(2), number(3))
		if !ok || number(4) > 23 || number(5) > 59 {
			continue
		}
		start := day.Add(time.Duration(number(4)*60+number(5)) * time.Minute)
		if !m.inTime(start) {
			continue
		}
		way := Way{
			Kind: "train", Key: "train:" + group(8) + ":" + day.Format(time.DateOnly) + ":" + group(6), State: state, Reference: code, Number: group(8),
			From: WayStop{Name: group(6), Time: start.Format(wayMinute), Zone: "Asia/Shanghai"}, To: WayStop{Name: group(7), Zone: "Asia/Shanghai"},
		}
		if seat := strings.Join(strings.Fields(group(9)), ""); seat != "" {
			way.Seats = []string{seat}
		}
		end := len(m.body)
		if i+1 < len(legs) {
			end = legs[i+1][0]
		}
		if gate := trainGate.FindStringSubmatch(m.body[leg[1]:min(end, leg[1]+400)]); gate != nil {
			way.From.Gate = gate[1]
		}
		// Two people on one train are two sentences.
		if known := slices.IndexFunc(ways, func(other Way) bool { return other.Key == way.Key }); known >= 0 {
			ways[known].Seats = append(ways[known].Seats, way.Seats...)
			continue
		}
		ways = append(ways, way)
	}
	return ways
}

// MARK: Flights

var (
	flightNumber = regexp.MustCompile(`(?:^|[^A-Za-z0-9])([A-Z][A-Z0-9]|[0-9][A-Z])\s?(\d{3,4})(?:[^0-9A-Za-z]|$)`)
	flightWord   = regexp.MustCompile(`(?i:航班(?:号)?|班次|flight(?:\s*(?:no\.?|number))?)\s*[:#]?\s*$`)
	placeCode    = regexp.MustCompile(`(?:^|[^A-Za-z])([A-Z]{3})(?:[^A-Za-z]|$)`)
	terminal     = regexp.MustCompile(`^[\s)]*(?:机场|国际机场|Airport)?\s*[(]?(?:航站楼\s*|(?i:terminal)\s*)?(T\d[A-Z]?|\d[A-Z]?号航站楼)`)
	flightSeat   = regexp.MustCompile(`(?:座位(?:号)?|(?i:seat)s?)\s*:?\s*(\d{1,2}[A-K])(?:[^A-Za-z0-9]|$)`)
	flightGate   = regexp.MustCompile(`(?:登机口|(?i:\bgate))\s*:?\s*([A-Z]?\d{1,3}[A-Z]?)(?:[^A-Za-z0-9]|$)`)
	flightBags   = regexp.MustCompile(`(?:行李(?:额)?|(?i:baggage))[^\d\n]{0,12}(\d{1,2})\s*(?:(?i:kg)|公斤|千克)`)
)

type foundPlace struct {
	airport *airport
	// name is what the mail calls it; "" where it has the code alone.
	name       string
	start, end int
}

// places finds the airports a text names, by code or by name, in its order; one that is named twice in a row, as "上海浦东 (PVG)", is one.
func places(text string) []foundPlace {
	var found []foundPlace
	for _, at := range placeCode.FindAllStringSubmatchIndex(text, 60) {
		if known := airportByCode[text[at[2]:at[3]]]; known != nil {
			found = append(found, foundPlace{known, "", at[2], at[3]})
		}
	}
	for _, name := range airportNames {
		for from := 0; ; {
			at := strings.Index(text[from:], name.name)
			if at < 0 || len(found) > 60 {
				break
			}
			start, end := from+at, from+at+len(name.name)
			from = end
			if !slices.ContainsFunc(found, func(other foundPlace) bool { return start < other.end && other.start < end }) {
				found = append(found, foundPlace{name.airport, name.name, start, end})
			}
		}
	}
	slices.SortFunc(found, func(a, b foundPlace) int { return a.start - b.start })
	var once []foundPlace
	for _, place := range found {
		if n := len(once); n > 0 && once[n-1].airport == place.airport {
			if once[n-1].name == "" {
				once[n-1].name = place.name
			}
			once[n-1].end = place.end
			continue
		}
		once = append(once, place)
	}
	return once
}

func (m wayMail) flights(state string) []Way {
	code := m.reference(true)
	if code == "" {
		return nil
	}
	type number struct {
		name       string
		airline    string
		start, end int
	}
	var numbers []number
	for _, at := range flightNumber.FindAllStringSubmatchIndex(m.body, 60) {
		airline, known := airlines[m.body[at[2]:at[3]]]
		if !known {
			continue
		}
		before := m.body[max(0, at[2]-40):at[2]]
		// "MU523" by itself could be a part's number. It is a flight after that word or its airline, and in a table under a head that says so.
		if !flightWord.MatchString(before) && !strings.Contains(before, airline) && !strings.Contains(before, "航空") &&
			!strings.Contains(m.body[max(0, at[2]-300):at[2]], "航班") && !strings.Contains(strings.ToLower(m.body[max(0, at[2]-300):at[2]]), "flight") {
			continue
		}
		name := m.body[at[2]:at[3]] + " " + m.body[at[4]:at[5]]
		if n := len(numbers); n > 0 && numbers[n-1].name == name && at[2]-numbers[n-1].end < 40 {
			numbers[n-1].end = at[5]
			continue
		}
		numbers = append(numbers, number{name, airline, at[2], at[5]})
	}
	var ways []Way
	legEnd := 0
	for i, found := range numbers {
		start, end := max(legEnd, found.start-120), min(len(m.body), found.end+600)
		if i+1 < len(numbers) {
			end = min(end, numbers[i+1].start)
		}
		for start < found.start && !utf8.RuneStart(m.body[start]) {
			start++
		}
		window := cutBytes(m.body[start:], end-start)
		days, hours, stops := m.days(window), clocks(window), places(window)
		// What stands before the number can be the moment the ticket was bought. A day after it, and an hour after that, are the flight's own.
		flight := found.start - start
		later, hoursLater := days, hours
		for len(later) > 0 && later[0].start < flight {
			later = later[1:]
		}
		for len(hoursLater) > 0 && hoursLater[0].start < flight {
			hoursLater = hoursLater[1:]
		}
		if len(later) > 0 && len(hoursLater) > 0 && later[0].start < hoursLater[0].start {
			days, hours = later, hoursLater
		} else if len(hoursLater) >= 2 {
			hours = hoursLater
		}
		if len(days) == 0 || len(days) > 2 || len(hours) == 0 || len(stops) != 2 {
			continue
		}
		if len(days) == 2 && days[1].day.Sub(days[0].day).Abs() > 24*time.Hour {
			continue
		}
		leaves := at(days[0].day, hours[0])
		if !m.inTime(leaves) {
			continue
		}
		way := Way{
			Kind: "flight", Key: "flight:" + strings.ReplaceAll(found.name, " ", "") + ":" + days[0].day.Format(time.DateOnly), State: state, Reference: code,
			Carrier: found.airline, Number: found.name, From: stopAt(stops[0], window), To: stopAt(stops[1], window),
		}
		way.From.Time = leaves.Format(wayMinute)
		if len(hours) > 1 {
			day := days[0].day
			if len(days) == 2 && days[1].start < hours[1].start {
				day = days[1].day
			}
			way.To.Time = at(day, hours[1]).Format(wayMinute)
		}
		if seat := flightSeat.FindStringSubmatch(window); seat != nil {
			way.Seats = []string{seat[1]}
		}
		if gate := flightGate.FindStringSubmatch(window); gate != nil {
			way.From.Gate = gate[1]
		}
		if bags := flightBags.FindStringSubmatch(window); bags != nil {
			way.Baggage = bags[1] + " kg"
		}
		ways = append(ways, way)
		// The next one begins after all that was this one's, its last hour above all.
		legEnd = start + max(stops[1].end, hours[min(1, len(hours)-1)].end)
	}
	return ways
}

func stopAt(place foundPlace, text string) WayStop {
	stop := WayStop{Code: place.airport.code, Name: place.name, Zone: place.airport.zone}
	if stop.Name == "" {
		stop.Name = place.airport.nameFor(text)
	}
	if match := terminal.FindStringSubmatch(text[place.end:]); match != nil {
		stop.Terminal = strings.TrimSuffix(match[1], "号航站楼")
		if !strings.HasPrefix(stop.Terminal, "T") {
			stop.Terminal = "T" + stop.Terminal
		}
	}
	return stop
}

// MARK: Stays

var (
	stayName    = regexp.MustCompile(`(?:酒店名称|酒店|住宿|民宿|(?i:property|hotel(?: name)?))\s*:\s*([^\n]{2,60})`)
	stayAt      = regexp.MustCompile(`(?i)\b(?:booking|reservation|stay)(?: is confirmed| confirmed)? at (.{2,60}?)(?: is confirmed|[!.]|$)`)
	stayArrives = regexp.MustCompile(`入住(?:日期|时间)?|(?i:check[- ]?in(?: date)?)`)
	stayLeaves  = regexp.MustCompile(`离店(?:日期|时间)?|退房(?:日期|时间)?|(?i:check[- ]?out(?: date)?)`)
)

func (m wayMail) stays(state string) []Way {
	code := m.reference(false)
	name := ""
	if match := stayAt.FindStringSubmatch(m.subject); match != nil {
		name = match[1]
	} else if match := stayName.FindStringSubmatch(m.body); match != nil {
		name = match[1]
	}
	name = strings.TrimSpace(name)
	if code == "" || name == "" {
		return nil
	}
	arrives, arrivesAt, ok := m.dayAfter(stayArrives)
	leaves, leavesAt, also := m.dayAfter(stayLeaves)
	nights := int(leaves.Sub(arrives).Hours() / 24)
	if !ok || !also || nights < 1 || nights > 60 || !m.inTime(arrives.Add(12*time.Hour)) {
		return nil
	}
	way := Way{Kind: "hotel", Key: "hotel:" + code, State: state, Reference: code, Title: name}
	way.From, way.To = WayStop{Time: arrives.Format(time.DateOnly)}, WayStop{Time: leaves.Format(time.DateOnly)}
	if arrivesAt != nil {
		way.From.Time = at(arrives, *arrivesAt).Format(wayMinute)
	}
	if leavesAt != nil {
		way.To.Time = at(leaves, *leavesAt).Format(wayMinute)
	}
	return []Way{way}
}

// dayAfter is the day, and perhaps the hour, that stands right after a word.
func (m wayMail) dayAfter(word *regexp.Regexp) (time.Time, *foundClock, bool) {
	for _, place := range word.FindAllStringIndex(m.body, 6) {
		rest := cutBytes(m.body[place[1]:], 90)
		days := m.days(rest)
		if len(days) == 0 || days[0].start > 30 {
			continue
		}
		after := rest[days[0].end:]
		if hours := clocks(cutBytes(after, 30)); len(hours) > 0 {
			return days[0].day, &hours[0], true
		}
		return days[0].day, nil, true
	}
	return time.Time{}, nil, false
}

// MARK: Parcels

var (
	parcelDelivered  = regexp.MustCompile(`已签收|已送达|已妥投|已投递|(?i:(?:has been|was|been) delivered|^delivered\b|\npackage delivered)`)
	parcelDelivering = regexp.MustCompile(`派送中|正在派送|派件中|正在派件|(?i:out for delivery)`)
	parcelMoving     = regexp.MustCompile(`运输中|已到达.{0,12}(?:转运|分拨|营业|中转)|(?i:in transit|on its way|on the way)`)
	parcelShipped    = regexp.MustCompile(`已发货|已出库|已揽收|已揽件|已寄出|(?i:has (?:been )?shipped|\bdispatched\b|^shipped\b|has been sent)`)
	parcelNotYet     = regexp.MustCompile(`即将发货|尚未发货|未发货|未签收|签收后|发货后|待发货|(?i:will (?:be )?ship|once .{0,20}ships?|when .{0,20}ships?|not (?:yet )?shipped)`)
	parcelExpected   = regexp.MustCompile(`(?:预计|预约)[^\n]{0,8}?(今天|今日|明天|后天|\d{1,2}\s*月\s*\d{1,2}\s*日|20\d{2}[-/.]\d{1,2}[-/.]\d{1,2})\s*(\d{1,2}:\d{2})?[^\n]{0,6}?(?:送达|到达|派送|送到)|(?i:(?:arriving|estimated delivery|expected (?:by|delivery))\s*:?\s*(today|tomorrow|(?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.? \d{1,2}|\d{1,2} (?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*))`)
	amazonOrder      = regexp.MustCompile(`(?:^|\D)(\d{3}-\d{7}-\d{7})(?:\D|$)`)
	amazonSubject    = regexp.MustCompile(`(?i)^(?:shipped|out for delivery|delivered|arriving [a-z]+|dispatched)\s*:\s*["“]?(?:(\d+)\s+)?(.{2,60}?)(?:\.{3}|…)?["”]?(?: and \d+ more.*)?$`)
	shopOrder        = regexp.MustCompile(`(?:订单(?:号|编号)?|(?i:order\s*(?:number|no\.?|#)?))\s*[:#]?\s*(\d{9,20})(?:\D|$)`)
	parcelTitle      = regexp.MustCompile(`(?:商品(?:名称)?|宝贝|(?i:item))\s*:\s*([^\n]{2,40})`)
	trackingLabel    = regexp.MustCompile(`(?:运单号|快递单号|物流单号|运单编号|(?i:tracking\s*(?:number|no\.?|id|#)))\s*:?\s*([0-9]{10,22})(?:\D|$)`)
)

type courier struct {
	name    string
	pattern *regexp.Regexp
	valid   func(string) bool
}

// Numbers a courier's form tells apart from any other.
var couriers = []courier{
	{"顺丰", regexp.MustCompile(`\bSF\d{12,13}\b`), nil}, {"京东", regexp.MustCompile(`\bJD[A-Z]{0,2}\d{11,13}\b`), nil}, {"圆通", regexp.MustCompile(`\bYT\d{13}\b`), nil},
	{"极兔", regexp.MustCompile(`\bJT\d{13}\b`), nil}, {"Amazon", regexp.MustCompile(`\bTBA\d{12}\b`), nil}, {"UPS", regexp.MustCompile(`\b1Z[0-9A-Z]{16}\b`), validUPS},
	{"", regexp.MustCompile(`\b[A-Z]{2}\d{9}[A-Z]{2}\b`), validS10},
}

// Couriers whose numbers are digits alone: read only after the word for them, with the courier as the sender or named close by.
var digitCouriers = []struct {
	name, domain string
	words        []string
	pattern      *regexp.Regexp
}{
	{"中通", "zto.com", []string{"中通"}, regexp.MustCompile(`^7\d{13}$`)}, {"韵达", "yundaex.com", []string{"韵达"}, regexp.MustCompile(`^\d{13,15}$`)},
	{"申通", "sto.cn", []string{"申通"}, regexp.MustCompile(`^77\d{13}$`)}, {"顺丰", "sf-express.com", []string{"顺丰"}, regexp.MustCompile(`^\d{12,15}$`)},
	{"FedEx", "fedex.com", []string{"FedEx"}, regexp.MustCompile(`^\d{12}$`)}, {"DHL", "dhl.com", []string{"DHL"}, regexp.MustCompile(`^\d{10}$`)},
	{"USPS", "usps.com", []string{"USPS"}, regexp.MustCompile(`^9\d{21}$`)},
}

func (m wayMail) parcels(head string) []Way {
	state := m.parcelState()
	if state == "" {
		return nil
	}
	way := Way{Kind: "parcel", State: state}
	all := m.subject + "\n" + m.body
	for _, one := range couriers {
		if number := one.pattern.FindString(all); number != "" && (one.valid == nil || one.valid(number)) {
			way.Carrier, way.Number = one.name, number
			break
		}
	}
	if way.Number == "" {
		way.Carrier, way.Number = m.labelledNumber(all)
	}
	if label, _, _ := strings.Cut(m.domain, "."); label == "amazon" {
		if order := amazonOrder.FindStringSubmatch(all); order != nil {
			way.Reference = order[1]
		}
		if match := amazonSubject.FindStringSubmatch(strings.TrimSpace(m.subject)); match != nil {
			way.Title = strings.Trim(match[2], ` "“”`)
			if match[1] != "" && match[1] != "1" {
				way.Title += " × " + match[1]
			}
		}
		way.Carrier = "Amazon"
	} else if order := shopOrder.FindStringSubmatch(all); order != nil && order[1] != way.Number {
		way.Reference = order[1]
	}
	if way.Number == "" && way.Reference == "" {
		return nil
	}
	if match := parcelTitle.FindStringSubmatch(m.body); way.Title == "" && match != nil {
		way.Title = strings.TrimSpace(match[1])
	}
	way.To.Time = m.expected(head)
	// The order holds through all mails about it; the number is often missing in the first.
	way.Key = "parcel:" + m.domain + ":" + way.Reference
	if way.Reference == "" {
		way.Key = "parcel:" + way.Number
	}
	return []Way{way}
}

func (m wayMail) parcelState() string {
	for _, text := range []string{m.subject, cutBytes(m.body, 1800)} {
		text = parcelNotYet.ReplaceAllString(text, " ")
		switch {
		case parcelDelivered.MatchString(text):
			return "delivered"
		case parcelDelivering.MatchString(text):
			return "delivering"
		case parcelMoving.MatchString(text):
			return "moving"
		case parcelShipped.MatchString(text):
			return "shipped"
		}
	}
	return ""
}

func (m wayMail) labelledNumber(text string) (carrier, number string) {
	for _, place := range trackingLabel.FindAllStringSubmatchIndex(text, 6) {
		number := text[place[2]:place[3]]
		near := text[max(0, place[0]-120):min(len(text), place[1]+120)]
		for _, one := range digitCouriers {
			isNamed := m.domain == one.domain || slices.ContainsFunc(one.words, func(word string) bool { return strings.Contains(near, word) })
			if isNamed && one.pattern.MatchString(number) {
				return one.name, number
			}
		}
	}
	return "", ""
}

// expected is when a parcel should come, as the mail says it on the day it was sent.
func (m wayMail) expected(head string) string {
	match := parcelExpected.FindStringSubmatch(head)
	if match == nil || m.sent.IsZero() {
		return ""
	}
	today := time.Date(m.sent.Year(), m.sent.Month(), m.sent.Day(), 0, 0, 0, 0, time.UTC)
	day := today
	switch word := strings.ToLower(match[1] + match[3]); word {
	case "今天", "今日", "today":
	case "明天", "tomorrow":
		day = today.AddDate(0, 0, 1)
	case "后天":
		day = today.AddDate(0, 0, 2)
	default:
		days := m.days(word)
		if len(days) == 0 {
			return ""
		}
		day = days[0].day
	}
	if day.Sub(today) > 60*24*time.Hour || day.Before(today.AddDate(0, 0, -1)) {
		return ""
	}
	if hours := clocks(match[2]); len(hours) > 0 {
		return at(day, hours[0]).Format(wayMinute)
	}
	return day.Format(time.DateOnly)
}

// validUPS checks the last digit of a "1Z" number.
func validUPS(number string) bool {
	sum := 0
	for i, r := range number[2:17] {
		value := int(r - '0')
		if r >= 'A' && r <= 'Z' {
			value = (int(r) - 63) % 10
		}
		if i%2 == 1 {
			value *= 2
		}
		sum += value
	}
	return int(number[17]-'0') == (10-sum%10)%10
}

// validS10 checks a postal number ("RB123456785GB", UPU S10).
func validS10(number string) bool {
	sum := 0
	for i, weight := range []int{8, 6, 4, 2, 3, 5, 9, 7} {
		sum += weight * int(number[2+i]-'0')
	}
	check := 11 - sum%11
	switch check {
	case 10:
		check = 0
	case 11:
		check = 5
	}
	return int(number[10]-'0') == check
}

// MARK: What a page says of itself

func markedWay(item map[string]any, domain string, sent time.Time) []Way {
	mail := wayMail{domain: domain, sent: sent}
	object := func(from map[string]any, name string) map[string]any {
		switch value := from[name].(type) {
		case map[string]any:
			return value
		case []any:
			if len(value) > 0 {
				first, _ := value[0].(map[string]any)
				return first
			}
		}
		return nil
	}
	text := func(from map[string]any, names ...string) string {
		for _, name := range names {
			switch value := from[name].(type) {
			case string:
				if value = strings.TrimSpace(value); value != "" && len(value) <= 200 {
					return value
				}
			case float64:
				return strconv.FormatFloat(value, 'f', -1, 64)
			}
		}
		return ""
	}
	way := Way{State: "booked", Reference: text(item, "reservationNumber", "reservationId")}
	if status := text(item, "reservationStatus", "orderStatus"); strings.Contains(status, "Cancel") {
		way.State = "cancelled"
	}
	place := func(from map[string]any, name string) WayStop {
		value := object(from, name)
		stop := WayStop{Code: strings.ToUpper(text(value, "iataCode")), Name: text(value, "name")}
		if known := airportByCode[stop.Code]; known != nil {
			stop.Zone = known.zone
			if stop.Name == "" {
				stop.Name = known.nameFor("")
			}
		}
		return stop
	}
	about := object(item, "reservationFor")
	switch markedType(item) {
	case "FlightReservation":
		airline := object(about, "airline")
		if airline == nil {
			airline = object(about, "provider")
		}
		way.Kind, way.Carrier = "flight", text(airline, "name")
		way.Number = strings.ToUpper(text(about, "flightNumber"))
		if way.Number != "" && way.Number[0] >= '0' && way.Number[0] <= '9' && strings.Trim(way.Number, "0123456789") == "" {
			way.Number = strings.ToUpper(text(airline, "iataCode")) + " " + way.Number
		}
		way.From, way.To = place(about, "departureAirport"), place(about, "arrivalAirport")
		way.From.setTime(text(about, "departureTime"))
		way.To.setTime(text(about, "arrivalTime"))
		way.From.Terminal, way.From.Gate, way.To.Terminal = text(about, "departureTerminal"), text(about, "departureGate"), text(about, "arrivalTerminal")
		if seat := text(item, "airplaneSeat"); seat != "" {
			way.Seats = []string{seat}
		} else if seat := text(object(object(item, "reservedTicket"), "ticketedSeat"), "seatNumber"); seat != "" {
			way.Seats = []string{seat}
		}
		if way.Reference == "" || way.Number == "" || way.From.Time == "" || way.From.Name == "" || way.To.Name == "" {
			return nil
		}
		way.Key = "flight:" + strings.ReplaceAll(way.Number, " ", "") + ":" + way.From.Time[:len(time.DateOnly)]
	case "TrainReservation":
		way.Kind, way.Number = "train", text(about, "trainNumber", "trainName")
		way.From, way.To = place(about, "departureStation"), place(about, "arrivalStation")
		way.From.setTime(text(about, "departureTime"))
		way.To.setTime(text(about, "arrivalTime"))
		way.From.Gate = text(about, "departurePlatform")
		if way.Reference == "" || way.Number == "" || way.From.Time == "" || way.From.Name == "" || way.To.Name == "" {
			return nil
		}
		way.Key = "train:" + way.Number + ":" + way.From.Time[:len(time.DateOnly)] + ":" + way.From.Name
	case "LodgingReservation":
		way.Kind, way.Title = "hotel", text(about, "name")
		way.From.setTime(text(item, "checkinDate", "checkinTime"))
		way.To.setTime(text(item, "checkoutDate", "checkoutTime"))
		if way.Reference == "" || way.Title == "" || way.From.Time == "" || way.To.Time == "" {
			return nil
		}
		way.Key = "hotel:" + way.Reference
	case "ParcelDelivery", "Order":
		order := item
		if markedType(item) == "ParcelDelivery" {
			order = object(item, "partOfOrder")
		}
		way.Kind, way.Reference = "parcel", text(order, "orderNumber")
		way.Number, way.Carrier = text(item, "trackingNumber"), text(object(item, "carrier"), "name")
		goods := object(item, "itemShipped")
		if goods == nil {
			goods = object(object(item, "acceptedOffer"), "itemOffered")
		}
		way.Title = text(goods, "name")
		way.To.setTime(text(item, "expectedArrivalUntil", "expectedArrivalFrom"))
		status := text(item, "orderStatus") + text(order, "orderStatus")
		switch {
		case strings.Contains(status, "Cancel"):
			way.State = "cancelled"
		case strings.Contains(status, "Delivered"):
			way.State = "delivered"
		case strings.Contains(status, "InTransit"):
			way.State = "moving"
		case way.Number != "":
			way.State = "shipped"
		default:
			// Paid for, and nothing on its way yet.
			return nil
		}
		if way.Reference == "" && way.Number == "" {
			return nil
		}
		way.Key = "parcel:" + domain + ":" + way.Reference
		if way.Reference == "" {
			way.Key = "parcel:" + way.Number
		}
		return []Way{way}
	default:
		return nil
	}
	if start, err := time.Parse(time.DateOnly, way.From.Time[:len(time.DateOnly)]); err != nil || !mail.inTime(start.Add(12*time.Hour)) {
		return nil
	}
	return []Way{way}
}

// setTime reads "2026-12-30T09:35:00+08:00", with or without its seconds, its offset and its hour.
func (s *WayStop) setTime(value string) {
	value = strings.Replace(value, " ", "T", 1)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04Z07:00", "2006-01-02T15:04:05Z0700"} {
		if moment, err := time.Parse(layout, value); err == nil {
			_, seconds := moment.Zone()
			minutes := seconds / 60
			s.Time, s.Offset = moment.Format(wayMinute), &minutes
			return
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", wayMinute} {
		if moment, err := time.Parse(layout, value); err == nil {
			s.Time = moment.Format(wayMinute)
			return
		}
	}
	if day, err := time.Parse(time.DateOnly, value); err == nil {
		s.Time = day.Format(time.DateOnly)
	}
}

// String keeps what a mail says out of anything that prints a Way by accident.
func (w Way) String() string { return fmt.Sprintf("way(%s)", w.Kind) }
