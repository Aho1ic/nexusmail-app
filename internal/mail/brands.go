package mail

import "strings"

// phishingBrand is a brand phishing mail most often pretends to be, for DetectPhishing.
//
//   - Names are what a display name says when it claims to be the brand, lower case: "paypal", "支付宝".
//   - Domains are every registrable domain (public suffix plus one label) the brand sends mail or links from. A
//     missing one turns the brand's own mail into a false alarm, so a brand goes in only with its domains complete.
//   - Token is the registrable label a look-alike domain imitates ("paypal" in paypa1.com, paypal-verify.top).
//     Distinctive marks a token that is not an ordinary word: only those are compared letter by letter or found
//     inside longer labels; an ordinary one ("apple", "amazon", "chase") counts only as a hyphenated part.
//   - CountryVariants lets token plus any common country suffix count as the brand's own (amazon.co.jp, apple.com.cn).
type phishingBrand struct {
	Name            string
	Names           []string
	Domains         []string
	Token           string
	Distinctive     bool
	CountryVariants bool
}

var phishingBrands = []phishingBrand{
	// Technology and accounts.
	{Name: "Apple", Names: []string{"apple", "apple id", "icloud", "app store", "苹果", "蘋果"},
		Domains: []string{"apple.com", "icloud.com", "me.com", "mac.com", "appleid.com", "apple.news", "itunes.com", "apple.co"},
		Token:   "apple", CountryVariants: true},
	{Name: "iCloud", Names: []string{"icloud"}, Domains: []string{"icloud.com", "apple.com", "me.com"}, Token: "icloud", Distinctive: true},
	{Name: "Microsoft", Names: []string{"microsoft", "microsoft account", "outlook", "office 365", "microsoft 365", "微软", "微軟"},
		Domains: []string{"microsoft.com", "outlook.com", "live.com", "hotmail.com", "office.com", "office365.com",
			"microsoftonline.com", "microsoft365.com", "azure.com", "xbox.com", "skype.com", "bing.com", "msn.com",
			"windows.com", "sharepoint.com", "onmicrosoft.com", "microsoftstore.com", "mail.microsoft", "aka.ms"},
		Token: "microsoft", Distinctive: true, CountryVariants: true},
	{Name: "Outlook", Names: []string{"outlook"}, Domains: []string{"outlook.com", "microsoft.com", "live.com", "office.com", "office365.com"},
		Token: "outlook", Distinctive: true},
	{Name: "Google", Names: []string{"google", "gmail", "google account", "谷歌"},
		Domains: []string{"google.com", "gmail.com", "googlemail.com", "youtube.com", "withgoogle.com", "google.cn", "youtu.be", "goo.gl", "g.co", "gstatic.com", "googlegroups.com"},
		Token:   "google", Distinctive: true, CountryVariants: true},
	{Name: "Facebook", Names: []string{"facebook", "meta"}, Domains: []string{"facebook.com", "facebookmail.com", "meta.com", "fb.com", "fb.me"},
		Token: "facebook", Distinctive: true},
	{Name: "Instagram", Names: []string{"instagram"}, Domains: []string{"instagram.com", "mail.instagram.com", "facebookmail.com", "meta.com"},
		Token: "instagram", Distinctive: true},
	{Name: "WhatsApp", Names: []string{"whatsapp"}, Domains: []string{"whatsapp.com", "whatsapp.net", "wa.me", "facebookmail.com", "meta.com"},
		Token: "whatsapp", Distinctive: true},
	{Name: "LinkedIn", Names: []string{"linkedin", "领英", "領英"}, Domains: []string{"linkedin.com", "licdn.com", "linkedin.cn", "lnkd.in"},
		Token: "linkedin", Distinctive: true},
	{Name: "Netflix", Names: []string{"netflix"}, Domains: []string{"netflix.com", "netflix.net", "nflxext.com", "nflximg.net"},
		Token: "netflix", Distinctive: true},
	{Name: "X", Names: []string{"twitter", "x corp"}, Domains: []string{"twitter.com", "x.com", "t.co", "twimg.com"},
		Token: "twitter", Distinctive: true},
	{Name: "Telegram", Names: []string{"telegram"}, Domains: []string{"telegram.org", "telegram.me", "t.me"}, Token: "telegram", Distinctive: true},
	{Name: "Discord", Names: []string{"discord"}, Domains: []string{"discord.com", "discordapp.com", "discord.gg"}, Token: "discord", Distinctive: true},
	{Name: "GitHub", Names: []string{"github"}, Domains: []string{"github.com", "githubusercontent.com", "github.blog", "githubapp.com"}, Token: "github", Distinctive: true},
	{Name: "Dropbox", Names: []string{"dropbox"}, Domains: []string{"dropbox.com", "dropboxmail.com"}, Token: "dropbox", Distinctive: true},
	{Name: "DocuSign", Names: []string{"docusign"}, Domains: []string{"docusign.com", "docusign.net"}, Token: "docusign", Distinctive: true},
	{Name: "Adobe", Names: []string{"adobe"}, Domains: []string{"adobe.com", "adobesign.com", "echosign.com"}, Token: "adobe"},
	{Name: "Steam", Names: []string{"steam", "steam support"}, Domains: []string{"steampowered.com", "steamcommunity.com", "valvesoftware.com"},
		Token: "steampowered", Distinctive: true},
	// Payments, banks and cards.
	{Name: "PayPal", Names: []string{"paypal", "贝宝"}, Domains: []string{"paypal.com", "paypal.me", "paypal-communication.com", "paypalobjects.com", "py.pl"},
		Token: "paypal", Distinctive: true, CountryVariants: true},
	{Name: "Stripe", Names: []string{"stripe"}, Domains: []string{"stripe.com", "stripe.network"}, Token: "stripe"},
	{Name: "Visa", Names: []string{"visa"}, Domains: []string{"visa.com", "visa.com.cn"}, Token: "visa"},
	{Name: "Mastercard", Names: []string{"mastercard", "万事达", "萬事達"}, Domains: []string{"mastercard.com", "mastercardservices.com", "mastercard.us"}, Token: "mastercard", Distinctive: true, CountryVariants: true},
	{Name: "American Express", Names: []string{"american express", "amex", "美国运通"}, Domains: []string{"americanexpress.com", "aexp.com", "amex.com"},
		Token: "americanexpress", Distinctive: true},
	{Name: "Chase", Names: []string{"chase", "chase bank"}, Domains: []string{"chase.com", "jpmorgan.com", "jpmorganchase.com"}, Token: "chase"},
	{Name: "Bank of America", Names: []string{"bank of america"}, Domains: []string{"bankofamerica.com", "bofa.com", "ealerts.bankofamerica.com"},
		Token: "bankofamerica", Distinctive: true},
	{Name: "Wells Fargo", Names: []string{"wells fargo"}, Domains: []string{"wellsfargo.com", "wf.com"}, Token: "wellsfargo", Distinctive: true},
	{Name: "HSBC", Names: []string{"hsbc", "汇丰", "滙豐"}, Domains: []string{"hsbc.com", "hsbc.co.uk", "hsbc.com.hk", "hsbc.com.cn", "hsbc.com.sg"},
		Token: "hsbc", CountryVariants: true},
	{Name: "支付宝", Names: []string{"支付宝", "支付寶", "alipay"}, Domains: []string{"alipay.com", "alipay.cn", "alipayobjects.com", "antgroup.com", "alipay.hk"},
		Token: "alipay", Distinctive: true},
	{Name: "微信支付", Names: []string{"微信支付", "wechat pay"}, Domains: []string{"tenpay.com", "qq.com", "wechat.com", "tencent.com", "weixin.qq.com"},
		Token: "tenpay", Distinctive: true},
	{Name: "中国工商银行", Names: []string{"中国工商银行", "工商银行", "工行", "icbc"}, Domains: []string{"icbc.com.cn", "icbc.com", "icbc-ltd.com"},
		Token: "icbc"},
	{Name: "中国建设银行", Names: []string{"中国建设银行", "建设银行", "建行", "ccb"}, Domains: []string{"ccb.com", "ccb.cn", "ccb.com.cn"}, Token: "ccb"},
	{Name: "中国农业银行", Names: []string{"中国农业银行", "农业银行", "农行"}, Domains: []string{"abchina.com", "abchina.com.cn"}, Token: "abchina", Distinctive: true},
	{Name: "中国银行", Names: []string{"中国银行", "中行", "bank of china"}, Domains: []string{"boc.cn", "bankofchina.com", "bocichina.com"}, Token: "bankofchina", Distinctive: true},
	{Name: "招商银行", Names: []string{"招商银行", "招行", "cmb"}, Domains: []string{"cmbchina.com", "cmbc.com.cn", "cmbwinglungbank.com", "cmbi.com.hk"},
		Token: "cmbchina", Distinctive: true},
	{Name: "交通银行", Names: []string{"交通银行", "交行"}, Domains: []string{"bankcomm.com", "95559.com.cn"}, Token: "bankcomm", Distinctive: true},
	{Name: "中国邮政储蓄银行", Names: []string{"中国邮政储蓄银行", "邮储银行"}, Domains: []string{"psbc.com"}, Token: "psbc"},
	{Name: "银联", Names: []string{"中国银联", "银联", "unionpay"}, Domains: []string{"unionpay.com", "95516.com", "unionpayintl.com"}, Token: "unionpay", Distinctive: true},
	// Shopping and services.
	{Name: "Amazon", Names: []string{"amazon", "amazon.com", "亚马逊", "亞馬遜"},
		Domains: []string{"amazon.com", "amazon.cn", "amazonaws.com", "amazon.jobs", "amazonpay.com", "primevideo.com", "audible.com", "a2z.com", "amzn.to", "amzn.com", "a.co"},
		Token:   "amazon", CountryVariants: true},
	{Name: "eBay", Names: []string{"ebay"}, Domains: []string{"ebay.com", "ebay.co.uk", "ebay.de", "ebay.com.au", "ebay.ca", "ebay.fr", "ebay.it"},
		Token: "ebay", CountryVariants: true},
	{Name: "Shopify", Names: []string{"shopify"}, Domains: []string{"shopify.com", "shopifyemail.com", "myshopify.com"}, Token: "shopify", Distinctive: true},
	{Name: "淘宝", Names: []string{"淘宝", "淘寶", "淘宝网", "taobao"}, Domains: []string{"taobao.com", "tmall.com", "alibaba.com", "taobao.hk", "alipay.com", "tb.cn"},
		Token: "taobao", Distinctive: true},
	{Name: "天猫", Names: []string{"天猫", "天貓", "tmall"}, Domains: []string{"tmall.com", "taobao.com", "alibaba.com"}, Token: "tmall", Distinctive: true},
	{Name: "阿里云", Names: []string{"阿里云", "阿里雲", "aliyun", "alibaba cloud"}, Domains: []string{"aliyun.com", "alibabacloud.com", "alibaba.com", "aliyuncs.com"},
		Token: "aliyun", Distinctive: true},
	{Name: "京东", Names: []string{"京东", "京東", "京东商城"}, Domains: []string{"jd.com", "jd.hk", "jdl.com", "jdpay.com", "360buy.com", "jd.id", "3.cn"}, Token: "jd"},
	{Name: "拼多多", Names: []string{"拼多多", "pinduoduo"}, Domains: []string{"pinduoduo.com", "yangkeduo.com", "temu.com"}, Token: "pinduoduo", Distinctive: true},
	{Name: "美团", Names: []string{"美团", "美團", "meituan"}, Domains: []string{"meituan.com", "dianping.com", "sankuai.com"}, Token: "meituan", Distinctive: true},
	{Name: "抖音", Names: []string{"抖音", "douyin"}, Domains: []string{"douyin.com", "bytedance.com", "tiktok.com", "iesdouyin.com"}, Token: "douyin", Distinctive: true},
	{Name: "TikTok", Names: []string{"tiktok"}, Domains: []string{"tiktok.com", "bytedance.com", "tiktokv.com"}, Token: "tiktok", Distinctive: true},
	{Name: "腾讯", Names: []string{"腾讯", "騰訊", "腾讯客服", "qq邮箱", "qq 邮箱", "微信", "wechat", "tencent"},
		Domains: []string{"qq.com", "tencent.com", "wechat.com", "foxmail.com", "tencentcloud.com", "weixin.com", "url.cn"},
		Token:   "tencent", Distinctive: true},
	{Name: "网易", Names: []string{"网易", "網易", "网易邮箱", "网易邮件中心", "netease"},
		Domains: []string{"163.com", "126.com", "yeah.net", "netease.com", "163.net", "188.com", "vip.163.com", "neteasegames.com"},
		Token:   "netease", Distinctive: true},
	{Name: "中国移动", Names: []string{"中国移动", "中國移動", "china mobile"}, Domains: []string{"10086.cn", "chinamobile.com", "139.com", "chinamobileltd.com"},
		Token: "chinamobile", Distinctive: true},
	{Name: "中国联通", Names: []string{"中国联通", "中國聯通", "china unicom"}, Domains: []string{"10010.com", "chinaunicom.cn", "chinaunicom.com", "wo.cn"},
		Token: "chinaunicom", Distinctive: true},
	{Name: "中国电信", Names: []string{"中国电信", "中國電信", "china telecom"}, Domains: []string{"189.cn", "chinatelecom.com.cn", "chinatelecom.cn", "21cn.com"},
		Token: "chinatelecom", Distinctive: true},
	{Name: "12306", Names: []string{"12306", "中国铁路12306", "铁路12306"}, Domains: []string{"12306.cn", "china-railway.com.cn", "rails.com.cn"}, Token: "12306"},
	{Name: "国家税务总局", Names: []string{"国家税务总局", "税务局"}, Domains: []string{"chinatax.gov.cn"}, Token: "chinatax", Distinctive: true},
	// Delivery.
	{Name: "顺丰", Names: []string{"顺丰", "順豐", "顺丰速运", "sf express"}, Domains: []string{"sf-express.com", "sf-international.com", "sfmail.sf-express.com"},
		Token: "sf-express", Distinctive: true},
	{Name: "DHL", Names: []string{"dhl", "dhl express"}, Domains: []string{"dhl.com", "dhl.de", "dpdhl.com", "dhl.co.uk", "dhl.fr", "dhl.nl", "dhl-news.com"},
		Token: "dhl", CountryVariants: true},
	{Name: "FedEx", Names: []string{"fedex", "联邦快递"}, Domains: []string{"fedex.com"}, Token: "fedex", Distinctive: true},
	{Name: "UPS", Names: []string{"ups"}, Domains: []string{"ups.com"}, Token: "ups"},
	{Name: "USPS", Names: []string{"usps", "us postal service"}, Domains: []string{"usps.com", "usps.gov"}, Token: "usps"},
	// Crypto.
	{Name: "Binance", Names: []string{"binance", "币安", "幣安"}, Domains: []string{"binance.com", "binance.us", "binance.info", "binance.org", "mailer.binance.com"},
		Token: "binance", Distinctive: true},
	{Name: "Coinbase", Names: []string{"coinbase"}, Domains: []string{"coinbase.com"}, Token: "coinbase", Distinctive: true},
	{Name: "OKX", Names: []string{"okx", "欧易"}, Domains: []string{"okx.com", "okex.com", "okx.cab"}, Token: "okx"},
	{Name: "MetaMask", Names: []string{"metamask"}, Domains: []string{"metamask.io", "consensys.io", "consensys.net"}, Token: "metamask", Distinctive: true},
}

// countrySuffixes are the public suffixes CountryVariants accepts after a brand's token.
var countrySuffixes = map[string]bool{
	"cn": true, "com.cn": true, "hk": true, "com.hk": true, "tw": true, "com.tw": true, "jp": true, "co.jp": true,
	"kr": true, "co.kr": true, "sg": true, "com.sg": true, "in": true, "co.in": true, "com.au": true, "co.nz": true,
	"ca": true, "com.mx": true, "com.br": true, "co.uk": true, "uk": true, "de": true, "fr": true, "it": true,
	"es": true, "nl": true, "be": true, "ch": true, "at": true, "se": true, "pl": true, "ie": true, "com.tr": true,
	"ae": true, "sa": true, "com.sa": true, "eg": true, "co.za": true, "com.my": true, "co.th": true, "com.ph": true,
	"co.id": true, "vn": true, "com.vn": true,
}

// privacyRelayDomains forward mail under the original sender's name from their own domain: the name is not a claim
// the relay makes.
var privacyRelayDomains = map[string]bool{
	"appleid.com": true, "duck.com": true, "mozmail.com": true, "simplelogin.com": true,
	"simplelogin.co": true, "aleeas.com": true, "slmails.com": true, "slmail.me": true, "anonaddy.me": true,
	"anonaddy.com": true, "addy.io": true, "33mail.com": true, "relay.firefox.com": true, "passmail.net": true,
	"passinbox.com": true,
}

// linkWrapperDomains are mail service and security gateway domains that every link of a message is routed through:
// a link text naming another site says nothing about where the link really ends. Kept to registrable domains.
var linkWrapperDomains = map[string]bool{
	"list-manage.com": true, "mailchimp.com": true, "mcusercontent.com": true, "mailchi.mp": true,
	"sendgrid.net": true, "sendgrid.com": true, "mandrillapp.com": true, "mailgun.org": true, "mailgun.net": true,
	"mlsend.com": true, "mailerlite.com": true, "sparkpostmail.com": true, "amazonses.com": true, "awstrack.me": true,
	"hubspotlinks.com": true, "hubspotemail.net": true, "hs-sites.com": true, "hubspot.com": true,
	"exacttarget.com": true, "exct.net": true, "constantcontact.com": true, "rs6.net": true, "createsend.com": true,
	"createsend1.com": true, "cmail19.com": true, "cmail20.com": true, "klaviyo.com": true, "klclick.com": true,
	"klclick1.com": true, "klclick2.com": true, "klclick3.com": true, "customeriomail.com": true, "postmarkapp.com": true,
	"pstmrk.it": true, "mailjet.com": true, "mjt.lu": true, "sendinblue.com": true, "brevo.com": true,
	"sendibm1.com": true, "sendibt2.com": true, "sendibt3.com": true, "aweber.com": true, "convertkit-mail.com": true,
	"convertkit-mail2.com": true, "ck.page": true, "substack.com": true, "beehiiv.com": true, "mlsend2.com": true,
	"sendcloud.net": true, "sendcloud.org": true, "urldefense.com": true, "urldefense.proofpoint.com": true,
	"mimecast.com": true, "mimecastprotect.com": true, "safelinks.protection.outlook.com": true, "messagelabs.com": true,
	"barracudanetworks.com": true, "cudasvc.com": true, "trendmicro.com": true, "linkprotect.cudasvc.com": true,
	"braze.com": true, "iterable.com": true, "links.iterable.com": true, "sailthru.com": true, "emarsys.net": true,
	"selligent.com": true, "acoustic.com": true, "e2ma.net": true, "intercom-mail.com": true, "intercom.io": true,
	"getresponse.com": true, "gr8.com": true, "zcsend.net": true, "zohocampaigns.com": true, "campaign-archive.com": true,
	"mailchannels.net": true, "smtp2go.com": true, "elasticemail.com": true, "edm.cn": true, "webpower.asia": true,
}

// brandOwning returns the brand registrable is an official domain of, or nil.
func brandOwning(registrable string) *phishingBrand {
	for index := range phishingBrands {
		if phishingBrands[index].owns(registrable) {
			return &phishingBrands[index]
		}
	}
	return nil
}

func (brand *phishingBrand) owns(registrable string) bool {
	for _, domain := range brand.Domains {
		if registrable == domain || strings.HasSuffix(registrable, "."+domain) {
			return true
		}
	}
	if brand.CountryVariants {
		if label, suffix, ok := strings.Cut(registrable, "."); ok && label == brand.Token && countrySuffixes[suffix] {
			return true
		}
	}
	return false
}
