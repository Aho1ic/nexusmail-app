package mail

import (
	"slices"
	"strings"
	"unicode"
)

type wayKind uint8

const (
	wayFlight wayKind = 1 << iota
	wayTrain
	wayHotel
	wayParcel
)

// waySenders are the registrable domains whose confirmations are read, and what each of them sells. A mail from anywhere else is read only
// when it is marked up. A domain that is missing costs a card; one too many could make a wrong one.
var waySenders = map[string]wayKind{
	"12306.cn": wayTrain, "rails.com.cn": wayTrain,
	// Airlines.
	"ceair.com": wayFlight, "csair.com": wayFlight, "csair.cn": wayFlight, "airchina.com": wayFlight, "airchina.com.cn": wayFlight, "hnair.com": wayFlight,
	"xiamenair.com": wayFlight, "sichuanair.com": wayFlight, "shenzhenair.com": wayFlight, "juneyaoair.com": wayFlight, "ch.com": wayFlight,
	"sda.cn": wayFlight, "tianjin-air.com": wayFlight, "ana.co.jp": wayFlight, "jal.com": wayFlight, "jal.co.jp": wayFlight, "flypeach.com": wayFlight,
	"singaporeair.com": wayFlight, "flyscoot.com": wayFlight, "cathaypacific.com": wayFlight, "hkexpress.com": wayFlight, "evaair.com": wayFlight,
	"china-airlines.com": wayFlight, "koreanair.com": wayFlight, "flyasiana.com": wayFlight, "thaiairways.com": wayFlight, "airasia.com": wayFlight,
	"united.com": wayFlight, "delta.com": wayFlight, "aa.com": wayFlight, "southwest.com": wayFlight, "jetblue.com": wayFlight, "alaskaair.com": wayFlight,
	"aircanada.ca": wayFlight, "aircanada.com": wayFlight, "ba.com": wayFlight, "britishairways.com": wayFlight, "lufthansa.com": wayFlight,
	"swiss.com": wayFlight, "airfrance.fr": wayFlight, "airfrance.com": wayFlight, "klm.com": wayFlight, "emirates.com": wayFlight, "qatarairways.com": wayFlight,
	"etihad.com": wayFlight, "easyjet.com": wayFlight, "ryanair.com": wayFlight, "finnair.com": wayFlight, "qantas.com": wayFlight, "turkishairlines.com": wayFlight,
	// Agencies.
	"ctrip.com": wayFlight | wayTrain | wayHotel, "trip.com": wayFlight | wayTrain | wayHotel, "fliggy.com": wayFlight | wayTrain | wayHotel,
	"alitrip.com": wayFlight | wayTrain | wayHotel, "qunar.com": wayFlight | wayTrain | wayHotel, "ly.com": wayFlight | wayTrain | wayHotel,
	"umetrip.com": wayFlight, "expedia.com": wayFlight | wayHotel, "booking.com": wayFlight | wayHotel, "agoda.com": wayFlight | wayHotel,
	// Places to stay.
	"hotels.com": wayHotel, "airbnb.com": wayHotel, "marriott.com": wayHotel, "hilton.com": wayHotel, "ihg.com": wayHotel, "hyatt.com": wayHotel,
	"accor.com": wayHotel, "huazhu.com": wayHotel, "shangri-la.com": wayHotel,
	// Parcels.
	"sf-express.com": wayParcel, "jd.com": wayParcel, "jingdong.com": wayParcel, "cainiao.com": wayParcel, "taobao.com": wayParcel, "tmall.com": wayParcel,
	"yto.net.cn": wayParcel, "zto.com": wayParcel, "yundaex.com": wayParcel, "sto.cn": wayParcel, "ems.com.cn": wayParcel, "dhl.com": wayParcel, "dhl.de": wayParcel,
	"ups.com": wayParcel, "fedex.com": wayParcel, "usps.com": wayParcel, "aliexpress.com": wayParcel, "ebay.com": wayParcel,
}

// wayKindsOf is what the sender of an address sells; nothing for one that is not known.
func wayKindsOf(address string) (domain string, kinds wayKind) {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return "", 0
	}
	ascii, _ := domainForms(strings.ToLower(strings.TrimSpace(address[at+1:])))
	domain = registrableDomain(ascii)
	if domain == "" {
		// The key of an order still needs whose it is.
		return ascii, 0
	}
	if label, _, _ := strings.Cut(domain, "."); label == "amazon" {
		return domain, wayParcel
	}
	return domain, waySenders[domain]
}

// airlines by their IATA code.
var airlines = map[string]string{
	"CA": "中国国航", "MU": "东方航空", "FM": "上海航空", "CZ": "南方航空", "HU": "海南航空", "MF": "厦门航空", "3U": "四川航空", "ZH": "深圳航空", "HO": "吉祥航空",
	"9C": "春秋航空", "SC": "山东航空", "GS": "天津航空", "JD": "首都航空", "KN": "中国联合航空", "TV": "西藏航空", "EU": "成都航空", "PN": "西部航空", "8L": "祥鹏航空",
	"CX": "Cathay Pacific", "UO": "HK Express", "HX": "Hong Kong Airlines", "NX": "Air Macau", "BR": "EVA Air", "CI": "China Airlines", "JX": "Starlux",
	"NH": "ANA", "JL": "Japan Airlines", "MM": "Peach", "GK": "Jetstar Japan", "KE": "Korean Air", "OZ": "Asiana", "7C": "Jeju Air", "SQ": "Singapore Airlines",
	"TR": "Scoot", "TG": "Thai Airways", "AK": "AirAsia", "D7": "AirAsia X", "FD": "Thai AirAsia", "MH": "Malaysia Airlines", "VN": "Vietnam Airlines",
	"UA": "United", "DL": "Delta", "AA": "American Airlines", "WN": "Southwest", "B6": "JetBlue", "AS": "Alaska Airlines", "AC": "Air Canada",
	"BA": "British Airways", "LH": "Lufthansa", "LX": "SWISS", "OS": "Austrian", "AF": "Air France", "KL": "KLM", "AY": "Finnair", "SK": "SAS", "IB": "Iberia",
	"TK": "Turkish Airlines", "EK": "Emirates", "QR": "Qatar Airways", "EY": "Etihad", "U2": "easyJet", "FR": "Ryanair", "QF": "Qantas", "NZ": "Air New Zealand",
}

type airport struct {
	code, zone string
	// The first is the one shown. Names a mail may write, the longest that fits is taken.
	names []string
}

// nameFor is the airport's name in the script of a text that has only its code.
func (a *airport) nameFor(text string) string {
	isChinese := strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) })
	for _, name := range a.names {
		if strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(unicode.Han, r) }) == isChinese {
			return name
		}
	}
	return a.names[0]
}

var airports = []airport{
	{"PEK", "Asia/Shanghai", []string{"北京首都", "首都国际机场", "首都机场"}}, {"PKX", "Asia/Shanghai", []string{"北京大兴", "大兴国际机场", "大兴机场"}},
	{"PVG", "Asia/Shanghai", []string{"上海浦东", "浦东国际机场", "浦东机场", "Shanghai Pudong"}}, {"SHA", "Asia/Shanghai", []string{"上海虹桥", "虹桥国际机场", "虹桥机场", "Shanghai Hongqiao"}},
	{"CAN", "Asia/Shanghai", []string{"广州白云", "白云机场", "广州", "Guangzhou"}}, {"SZX", "Asia/Shanghai", []string{"深圳宝安", "宝安机场", "深圳", "Shenzhen"}},
	{"CTU", "Asia/Shanghai", []string{"成都双流", "双流机场"}}, {"TFU", "Asia/Shanghai", []string{"成都天府", "天府机场"}},
	{"HGH", "Asia/Shanghai", []string{"杭州萧山", "萧山机场", "杭州", "Hangzhou"}}, {"NKG", "Asia/Shanghai", []string{"南京禄口", "禄口机场", "南京", "Nanjing"}},
	{"XIY", "Asia/Shanghai", []string{"西安咸阳", "咸阳机场", "西安", "Xi'an"}}, {"CKG", "Asia/Shanghai", []string{"重庆江北", "江北机场", "重庆", "Chongqing"}},
	{"KMG", "Asia/Shanghai", []string{"昆明长水", "长水机场", "昆明", "Kunming"}}, {"WUH", "Asia/Shanghai", []string{"武汉天河", "天河机场", "武汉", "Wuhan"}},
	{"CSX", "Asia/Shanghai", []string{"长沙黄花", "黄花机场", "长沙", "Changsha"}}, {"XMN", "Asia/Shanghai", []string{"厦门高崎", "高崎机场", "厦门", "Xiamen"}},
	{"FOC", "Asia/Shanghai", []string{"福州长乐", "长乐机场", "福州"}}, {"TAO", "Asia/Shanghai", []string{"青岛胶东", "胶东机场", "青岛", "Qingdao"}},
	{"TNA", "Asia/Shanghai", []string{"济南遥墙", "遥墙机场", "济南"}}, {"DLC", "Asia/Shanghai", []string{"大连周水子", "周水子机场", "大连", "Dalian"}},
	{"SHE", "Asia/Shanghai", []string{"沈阳桃仙", "桃仙机场", "沈阳"}}, {"HRB", "Asia/Shanghai", []string{"哈尔滨太平", "太平机场", "哈尔滨"}},
	{"CGQ", "Asia/Shanghai", []string{"长春龙嘉", "龙嘉机场", "长春"}}, {"TSN", "Asia/Shanghai", []string{"天津滨海", "滨海机场", "天津", "Tianjin"}},
	{"CGO", "Asia/Shanghai", []string{"郑州新郑", "新郑机场", "郑州"}}, {"HAK", "Asia/Shanghai", []string{"海口美兰", "美兰机场", "海口"}},
	{"SYX", "Asia/Shanghai", []string{"三亚凤凰", "凤凰机场", "三亚", "Sanya"}}, {"KWE", "Asia/Shanghai", []string{"贵阳龙洞堡", "龙洞堡机场", "贵阳"}},
	{"NNG", "Asia/Shanghai", []string{"南宁吴圩", "吴圩机场", "南宁"}}, {"KHN", "Asia/Shanghai", []string{"南昌昌北", "昌北机场", "南昌"}},
	{"HFE", "Asia/Shanghai", []string{"合肥新桥", "新桥机场", "合肥"}}, {"LHW", "Asia/Shanghai", []string{"兰州中川", "中川机场", "兰州"}},
	{"URC", "Asia/Shanghai", []string{"乌鲁木齐天山", "乌鲁木齐地窝堡", "乌鲁木齐"}}, {"LXA", "Asia/Shanghai", []string{"拉萨贡嘎", "贡嘎机场", "拉萨"}},
	{"NGB", "Asia/Shanghai", []string{"宁波栎社", "栎社机场", "宁波"}}, {"WNZ", "Asia/Shanghai", []string{"温州龙湾", "龙湾机场", "温州"}},
	{"WUX", "Asia/Shanghai", []string{"无锡硕放", "硕放机场", "无锡"}}, {"ZUH", "Asia/Shanghai", []string{"珠海金湾", "金湾机场", "珠海"}},
	{"TYN", "Asia/Shanghai", []string{"太原武宿", "武宿机场", "太原"}}, {"SJW", "Asia/Shanghai", []string{"石家庄正定", "正定机场", "石家庄"}},
	{"HKG", "Asia/Hong_Kong", []string{"香港", "Hong Kong"}}, {"MFM", "Asia/Macau", []string{"澳门", "Macau"}},
	{"TPE", "Asia/Taipei", []string{"台北桃园", "桃园机场", "Taipei"}}, {"TSA", "Asia/Taipei", []string{"台北松山", "松山机场"}}, {"KHH", "Asia/Taipei", []string{"高雄", "Kaohsiung"}},
	{"HND", "Asia/Tokyo", []string{"东京羽田", "羽田机场", "Tokyo Haneda", "Haneda"}}, {"NRT", "Asia/Tokyo", []string{"东京成田", "成田机场", "Tokyo Narita", "Narita"}},
	{"KIX", "Asia/Tokyo", []string{"大阪关西", "关西机场", "Osaka Kansai", "Kansai"}}, {"ITM", "Asia/Tokyo", []string{"大阪伊丹", "Osaka Itami"}},
	{"NGO", "Asia/Tokyo", []string{"名古屋", "Nagoya"}}, {"FUK", "Asia/Tokyo", []string{"福冈", "Fukuoka"}}, {"CTS", "Asia/Tokyo", []string{"札幌新千岁", "新千岁", "札幌", "Sapporo"}},
	{"OKA", "Asia/Tokyo", []string{"冲绳那霸", "那霸", "冲绳", "Okinawa"}}, {"ICN", "Asia/Seoul", []string{"首尔仁川", "仁川机场", "Seoul Incheon", "Incheon"}},
	{"GMP", "Asia/Seoul", []string{"首尔金浦", "Seoul Gimpo", "Gimpo"}}, {"PUS", "Asia/Seoul", []string{"釜山", "Busan"}}, {"CJU", "Asia/Seoul", []string{"济州", "Jeju"}},
	{"SIN", "Asia/Singapore", []string{"新加坡", "Singapore"}}, {"BKK", "Asia/Bangkok", []string{"曼谷素万那普", "Bangkok Suvarnabhumi"}}, {"DMK", "Asia/Bangkok", []string{"曼谷廊曼", "Bangkok Don Mueang"}},
	{"HKT", "Asia/Bangkok", []string{"普吉", "Phuket"}}, {"CNX", "Asia/Bangkok", []string{"清迈", "Chiang Mai"}}, {"KUL", "Asia/Kuala_Lumpur", []string{"吉隆坡", "Kuala Lumpur"}},
	{"SGN", "Asia/Ho_Chi_Minh", []string{"胡志明市", "Ho Chi Minh City"}}, {"HAN", "Asia/Ho_Chi_Minh", []string{"河内", "Hanoi"}}, {"DAD", "Asia/Ho_Chi_Minh", []string{"岘港", "Da Nang"}},
	{"MNL", "Asia/Manila", []string{"马尼拉", "Manila"}}, {"CGK", "Asia/Jakarta", []string{"雅加达", "Jakarta"}}, {"DPS", "Asia/Makassar", []string{"巴厘岛", "Denpasar", "Bali"}},
	{"DEL", "Asia/Kolkata", []string{"德里", "Delhi"}}, {"BOM", "Asia/Kolkata", []string{"孟买", "Mumbai"}}, {"DXB", "Asia/Dubai", []string{"迪拜", "Dubai"}},
	{"AUH", "Asia/Dubai", []string{"阿布扎比", "Abu Dhabi"}}, {"DOH", "Asia/Qatar", []string{"多哈", "Doha"}}, {"IST", "Europe/Istanbul", []string{"伊斯坦布尔", "Istanbul"}},
	{"LHR", "Europe/London", []string{"伦敦希思罗", "London Heathrow", "Heathrow"}}, {"LGW", "Europe/London", []string{"伦敦盖特威克", "London Gatwick", "Gatwick"}},
	{"STN", "Europe/London", []string{"London Stansted", "Stansted"}}, {"MAN", "Europe/London", []string{"曼彻斯特", "Manchester"}}, {"EDI", "Europe/London", []string{"爱丁堡", "Edinburgh"}},
	{"DUB", "Europe/Dublin", []string{"都柏林", "Dublin"}}, {"CDG", "Europe/Paris", []string{"巴黎戴高乐", "Paris Charles de Gaulle", "Charles de Gaulle"}},
	{"ORY", "Europe/Paris", []string{"巴黎奥利", "Paris Orly"}}, {"NCE", "Europe/Paris", []string{"尼斯", "Nice Côte d'Azur"}}, {"AMS", "Europe/Amsterdam", []string{"阿姆斯特丹", "Amsterdam"}},
	{"FRA", "Europe/Berlin", []string{"法兰克福", "Frankfurt"}}, {"MUC", "Europe/Berlin", []string{"慕尼黑", "Munich", "München"}}, {"BER", "Europe/Berlin", []string{"柏林", "Berlin"}},
	{"HAM", "Europe/Berlin", []string{"汉堡", "Hamburg"}}, {"DUS", "Europe/Berlin", []string{"杜塞尔多夫", "Düsseldorf"}}, {"ZRH", "Europe/Zurich", []string{"苏黎世", "Zurich", "Zürich"}},
	{"GVA", "Europe/Zurich", []string{"日内瓦", "Geneva"}}, {"VIE", "Europe/Vienna", []string{"维也纳", "Vienna", "Wien"}}, {"BRU", "Europe/Brussels", []string{"布鲁塞尔", "Brussels"}},
	{"CPH", "Europe/Copenhagen", []string{"哥本哈根", "Copenhagen"}}, {"ARN", "Europe/Stockholm", []string{"斯德哥尔摩", "Stockholm"}}, {"OSL", "Europe/Oslo", []string{"奥斯陆", "Oslo"}},
	{"HEL", "Europe/Helsinki", []string{"赫尔辛基", "Helsinki"}}, {"MAD", "Europe/Madrid", []string{"马德里", "Madrid"}}, {"BCN", "Europe/Madrid", []string{"巴塞罗那", "Barcelona"}},
	{"LIS", "Europe/Lisbon", []string{"里斯本", "Lisbon"}}, {"FCO", "Europe/Rome", []string{"罗马", "Rome Fiumicino"}}, {"MXP", "Europe/Rome", []string{"米兰", "Milan Malpensa"}},
	{"VCE", "Europe/Rome", []string{"威尼斯", "Venice"}}, {"ATH", "Europe/Athens", []string{"雅典", "Athens"}}, {"PRG", "Europe/Prague", []string{"布拉格", "Prague"}},
	{"BUD", "Europe/Budapest", []string{"布达佩斯", "Budapest"}}, {"WAW", "Europe/Warsaw", []string{"华沙", "Warsaw"}},
	{"JFK", "America/New_York", []string{"纽约肯尼迪", "New York JFK", "John F. Kennedy"}}, {"EWR", "America/New_York", []string{"纽约纽瓦克", "Newark"}}, {"LGA", "America/New_York", []string{"LaGuardia"}},
	{"BOS", "America/New_York", []string{"波士顿", "Boston"}}, {"IAD", "America/New_York", []string{"华盛顿杜勒斯", "Washington Dulles"}}, {"DCA", "America/New_York", []string{"Washington National"}},
	{"ATL", "America/New_York", []string{"亚特兰大", "Atlanta"}}, {"MIA", "America/New_York", []string{"迈阿密", "Miami"}}, {"ORD", "America/Chicago", []string{"芝加哥", "Chicago O'Hare"}},
	{"DFW", "America/Chicago", []string{"达拉斯", "Dallas"}}, {"IAH", "America/Chicago", []string{"休斯敦", "Houston"}}, {"DEN", "America/Denver", []string{"丹佛", "Denver"}},
	{"LAS", "America/Los_Angeles", []string{"拉斯维加斯", "Las Vegas"}}, {"LAX", "America/Los_Angeles", []string{"洛杉矶", "Los Angeles"}}, {"SFO", "America/Los_Angeles", []string{"旧金山", "San Francisco"}},
	{"SEA", "America/Los_Angeles", []string{"西雅图", "Seattle"}}, {"HNL", "Pacific/Honolulu", []string{"檀香山", "Honolulu"}}, {"YVR", "America/Vancouver", []string{"温哥华", "Vancouver"}},
	{"YYZ", "America/Toronto", []string{"多伦多", "Toronto"}}, {"GRU", "America/Sao_Paulo", []string{"圣保罗", "São Paulo"}}, {"SYD", "Australia/Sydney", []string{"悉尼", "Sydney"}},
	{"MEL", "Australia/Melbourne", []string{"墨尔本", "Melbourne"}}, {"BNE", "Australia/Brisbane", []string{"布里斯班", "Brisbane"}}, {"PER", "Australia/Perth", []string{"珀斯", "Perth"}},
	{"AKL", "Pacific/Auckland", []string{"奥克兰", "Auckland"}},
}

var airportByCode = func() map[string]*airport {
	byCode := make(map[string]*airport, len(airports))
	for i := range airports {
		byCode[airports[i].code] = &airports[i]
	}
	return byCode
}()

type airportName struct {
	name    string
	airport *airport
}

// airportNames has the longest first: "上海浦东" is not only "浦东机场".
var airportNames = func() []airportName {
	var names []airportName
	for i := range airports {
		for _, name := range airports[i].names {
			names = append(names, airportName{name, &airports[i]})
		}
	}
	slices.SortStableFunc(names, func(a, b airportName) int { return len(b.name) - len(a.name) })
	return names
}()
