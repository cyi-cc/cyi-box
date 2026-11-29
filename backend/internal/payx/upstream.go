// Package payx catfk.com 上游发卡平台对接：商户接口（merchantApi）走 Merchant-Token 鉴权，
// 买家接口（shopApi）无鉴权。提供登录、分类/商品自检、卡密库存维护、下单与支付状态查询。
package payx

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// apiError 上游业务错误。
type apiError struct{ msg string }

func (e *apiError) Error() string { return e.msg }

// errNeedRelogin 上游登录态失效的信号（HTML 登录页 / HTTP 401），merchantPost 捕获后自动重登重试。
var errNeedRelogin = errors.New("upstream re-login required")

// envelope 上游统一响应信封 {code,msg,data}；code==1 为成功。
type envelope struct {
	Code int64           `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type alipayQRMeta struct {
	RenewalURL    string
	Referer       string
	At            int64
	ExpirySeconds int
}

// Client 上游平台客户端（fun.Wired 单例）。
type Client struct {
	base     string
	httpCli  *http.Client
	proxyURL *url.URL

	mu           sync.Mutex
	token        string
	tokenAt      int64
	username     string
	password     string
	shop         string
	nickname     string
	channels     []Channel
	channelsAt   int64
	channelsShop string
	qrMeta       map[string]alipayQRMeta

	// 库存维护锁：确保同一时刻只有一个补库存流程（全程带锁）。
	stockMu  sync.Mutex
	ensuring chan struct{}
}

func (c *Client) New() error {
	c.base = "https://catfk.com"
	proxy := strings.TrimSpace(os.Getenv("CYIBOX_UPSTREAM_PROXY"))
	if proxy != "" {
		// 也兼容 host:port:user:pass 形式，统一按 socks5 代理解析。
		if !strings.Contains(proxy, "://") && strings.Count(proxy, ":") == 3 {
			parts := strings.SplitN(proxy, ":", 4)
			proxy = "socks5://" + url.UserPassword(parts[2], parts[3]).String() + "@" + parts[0] + ":" + parts[1]
		}
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" {
			return fmt.Errorf("CYIBOX_UPSTREAM_PROXY 格式错误")
		}
		c.proxyURL = u
	}
	c.httpCli = c.newHTTPClient(nil)
	return nil
}

func (c *Client) getProxy() *url.URL {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.proxyURL
}

func (c *Client) newHTTPClient(jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Jar: jar, Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		return c.getProxy(), nil
	}}}
}

// newDirectHTTPClient 支付宝官方收银台/续码请求直连。需要穿透限频的是 catfk，
// 支付宝本身不走住宅代理，否则一次抓码会把两个慢代理往返串起来。
func (c *Client) newDirectHTTPClient(jar http.CookieJar) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{Timeout: 30 * time.Second, Jar: jar, Transport: tr}
}

// SetProxy 设置上游 socks5/http 代理；host 为空表示直连。
func (c *Client) SetProxy(host, port, username, password string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		c.mu.Lock()
		c.proxyURL = nil
		c.mu.Unlock()
		return nil
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("代理端口不能为空")
	}
	u, err := url.Parse("socks5://" + url.UserPassword(strings.TrimSpace(username), password).String() + "@" + host + ":" + strings.TrimSpace(port))
	if err != nil {
		return fmt.Errorf("代理配置格式错误")
	}
	c.mu.Lock()
	c.proxyURL = u
	c.mu.Unlock()
	return nil
}

// Username 已配置的上游账号。
func (c *Client) Username() string { c.mu.Lock(); defer c.mu.Unlock(); return c.username }

// Shop 当前店铺买家链接 token。
func (c *Client) Shop() string { c.mu.Lock(); defer c.mu.Unlock(); return c.shop }

// Nickname 商户昵称。
func (c *Client) Nickname() string { c.mu.Lock(); defer c.mu.Unlock(); return c.nickname }

// TokenAge 当前令牌已存活秒数（0=未登录）。
func (c *Client) TokenAge() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == "" {
		return 0
	}
	return time.Now().Unix() - c.tokenAt
}

// SetCredentials 设定/更新上游账号凭据并立即登录验证。
func (c *Client) SetCredentials(username, password string) error {
	c.mu.Lock()
	c.username, c.password = username, password
	c.token, c.tokenAt = "", 0
	c.mu.Unlock()
	_, err := c.login()
	return err
}

// SetCredentialsLazy 仅落凭据不登录（启动时装配，首个请求时惰性登录）。
func (c *Client) SetCredentialsLazy(username, password string) {
	c.mu.Lock()
	c.username, c.password = username, password
	c.mu.Unlock()
}

// ClearCredentials 清除凭据（账号删除时）。
func (c *Client) ClearCredentials() {
	c.mu.Lock()
	c.username, c.password, c.token = "", "", ""
	c.mu.Unlock()
}

func (c *Client) login() (string, error) {
	c.mu.Lock()
	user, pass := c.username, c.password
	c.mu.Unlock()
	if user == "" || pass == "" {
		return "", &apiError{"上游账号未配置"}
	}
	var out struct {
		MerchantToken string `json:"merchant_token"`
	}
	if err := c.post(context.Background(), "/merchantApi/user/login",
		map[string]any{"username": user, "password": pass}, "", &out); err != nil {
		return "", err
	}
	if out.MerchantToken == "" {
		return "", &apiError{"上游登录未返回令牌"}
	}
	c.mu.Lock()
	c.token, c.tokenAt = out.MerchantToken, time.Now().Unix()
	c.mu.Unlock()
	return out.MerchantToken, nil
}

// ensureSession 返回有效令牌：无令牌或调用方要求重登时重新登录。
func (c *Client) ensureSession() (string, error) {
	c.mu.Lock()
	tok := c.token
	c.mu.Unlock()
	if tok != "" {
		return tok, nil
	}
	return c.login()
}

// merchantPost 商户接口调用：带 Merchant-Token；令牌失效（登录页/401）时自动重登并重试一次。
func (c *Client) merchantPost(ctx context.Context, path string, body, out any) error {
	tok, err := c.ensureSession()
	if err != nil {
		return err
	}
	err = c.postOnce(ctx, path, body, tok, out)
	if !errors.Is(err, errNeedRelogin) {
		return err
	}
	// 旧令牌失效：清缓存强制重登，再原样重试一次；仍失败则透出
	c.mu.Lock()
	c.token = ""
	c.mu.Unlock()
	tok, err = c.login()
	if err != nil {
		return fmt.Errorf("上游令牌失效且重登失败: %w", err)
	}
	if err = c.postOnce(ctx, path, body, tok, out); errors.Is(err, errNeedRelogin) {
		return &apiError{"上游令牌失效，重登后仍被拒绝"}
	}
	return err
}

// reloginMsg 上游业务错误文案是否属于登录态失效。
func reloginMsg(msg string) bool {
	for _, kw := range []string{"未登录", "请先登录", "登录已过期", "登录已失效", "重新登录", "登录状态"} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// post 通用调用：merchantToken 为空=买家接口；data 解码到 out。
func (c *Client) post(ctx context.Context, path string, body any, merchantToken string, out any) error {
	return c.postOnce(ctx, path, body, merchantToken, out)
}

func (c *Client) postOnce(ctx context.Context, path string, body any, merchantToken string, out any) error {
	raw, err := c.postRawOnce(ctx, path, body, merchantToken)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	// 令牌失效/被风控时上游会回 HTML 登录页，统一归为鉴权类错误触发重登
	if len(trimmed) > 0 && trimmed[0] == '<' {
		return fmt.Errorf("上游返回登录页（token 已失效）: %w", errNeedRelogin)
	}
	var env envelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return fmt.Errorf("上游响应解析失败: %w", err)
	}
	if env.Code != 1 {
		// 业务错误里带登录态文案（非 HTML/401 形态）同样触发重登
		if reloginMsg(env.Msg) {
			return fmt.Errorf("%s: %w", env.Msg, errNeedRelogin)
		}
		return &apiError{env.Msg}
	}
	if out != nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

func (c *Client) postRawOnce(ctx context.Context, path string, body any, merchantToken string) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if merchantToken != "" {
		req.Header.Set("merchant-token", merchantToken)
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("上游返回 HTTP 401: %w", errNeedRelogin)
	}
	// 5xx/HTML 网关故障单独报错；200 + HTML = 令牌失效被踢回登录页
	if resp.StatusCode >= 500 {
		return nil, &apiError{fmt.Sprintf("上游网关故障（HTTP %d）", resp.StatusCode)}
	}
	return data, nil
}

// postRaw 返回原始响应体（code!=1 也是合法应答的接口用）。
func (c *Client) postRaw(ctx context.Context, path string, body any) ([]byte, error) {
	return c.postRawOnce(ctx, path, body, "")
}

// ---------- 商户接口 ----------

// Userinfo 拉取商户资料，顺带刷新昵称与店铺公开 token。
func (c *Client) Userinfo(ctx context.Context) (nickname, shop string, err error) {
	var out struct {
		Nickname    string `json:"nickname"`
		LinkWebsite string `json:"link_website"`
	}
	if err := c.merchantPost(ctx, "/merchantApi/user/userinfo", map[string]any{}, &out); err != nil {
		return "", "", err
	}
	// link_website 可能是旧值，以 shop/getLink 返回的 /shop/<token> 为准
	shop = out.LinkWebsite
	var link struct {
		Link string `json:"link"`
	}
	if err := c.merchantPost(ctx, "/merchantApi/shop/getLink", map[string]any{}, &link); err == nil && link.Link != "" {
		if u, perr := url.Parse(link.Link); perr == nil && strings.HasPrefix(u.Path, "/shop/") {
			if seg := strings.Trim(u.Path[len("/shop/"):], "/"); seg != "" && !strings.Contains(seg, "/") {
				shop = seg
			}
		}
	}
	c.mu.Lock()
	if c.shop != shop {
		c.channels, c.channelsAt, c.channelsShop = nil, 0, ""
	}
	c.nickname, c.shop = out.Nickname, shop
	c.mu.Unlock()
	return out.Nickname, shop, nil
}

// MerchantGoods 商户商品列表项。
type MerchantGoods struct {
	ID        int64   `json:"id"`
	GoodsKey  string  `json:"goods_key"`
	Name      string  `json:"name"`
	Price     int64   `json:"-"` // 分
	PriceYuan float64 `json:"price"`
	Status    int64   `json:"status"`
	Stock     int64   `json:"-"`
	Extend    struct {
		StockCount int64 `json:"stock_count"`
	} `json:"extend"`
}

// GoodsList 商户商品列表（卡密类）。
func (c *Client) GoodsList(ctx context.Context, keywords string, current int64) ([]MerchantGoods, int64, error) {
	var out struct {
		Total int64           `json:"total"`
		List  []MerchantGoods `json:"list"`
	}
	body := map[string]any{
		"current": current, "pageSize": 20, "goods_type": "card",
		"status": 999, "name": keywords, "is_proxy": "0",
	}
	if err := c.merchantPost(ctx, "/merchantApi/Goods/list", body, &out); err != nil {
		return nil, 0, err
	}
	for i := range out.List {
		out.List[i].Price = yuanFen(out.List[i].PriceYuan)
		out.List[i].Stock = out.List[i].Extend.StockCount
	}
	return out.List, out.Total, nil
}

// GoodsInfo 商品详情：售价（分）、名称、库存张数。
func (c *Client) GoodsInfo(ctx context.Context, goodsID int64) (priceFen int64, name string, stock int64, err error) {
	var out struct {
		Name   string  `json:"name"`
		Price  float64 `json:"price"`
		Extend struct {
			StockCount int64 `json:"stock_count"`
		} `json:"extend"`
	}
	if err := c.merchantPost(ctx, "/merchantApi/Goods/info", map[string]any{"id": fmt.Sprint(goodsID)}, &out); err != nil {
		return 0, "", 0, err
	}
	return yuanFen(out.Price), out.Name, out.Extend.StockCount, nil
}

// CategoryListAll 全部卡密分类（value=分类 ID）。
func (c *Client) CategoryListAll(ctx context.Context) ([]Category, error) {
	var out []struct {
		Value int64  `json:"value"`
		Label string `json:"label"`
	}
	if err := c.merchantPost(ctx, "/merchantApi/GoodsCategory/listAll", map[string]any{"goods_type": "card"}, &out); err != nil {
		return nil, err
	}
	cats := make([]Category, 0, len(out))
	for _, v := range out {
		cats = append(cats, Category{ID: v.Value, Name: v.Label})
	}
	return cats, nil
}

// Category 卡密分类。
type Category struct {
	ID   int64
	Name string
}

// CategoryAdd 新建卡密分类（响应 data 为 null，需再查 listAll 拿 ID）。
func (c *Client) CategoryAdd(ctx context.Context, name string) error {
	return c.merchantPost(ctx, "/merchantApi/GoodsCategory/update", map[string]any{
		"id": 0, "name": name, "image": "", "sort": 0, "goods_type": "card",
	}, nil)
}

// GoodsAdd 新建卡密商品，返回商品 ID 与 goods_key。
func (c *Client) GoodsAdd(ctx context.Context, name string, categoryID int64, priceYuan float64) (int64, string, error) {
	var out struct {
		ID       int64  `json:"id"`
		GoodsKey string `json:"goods_key"`
	}
	body := map[string]any{
		"goods_type": "card", "id": 0, "name": name, "image": "", "category_id": categoryID,
		"price": priceYuan, "market_price": 0, "description": "", "sort": 0, "coupon_status": 1,
		"status": 1, "fee_payer": -1, "show": 1, "contact_format": "any", "agent_status": 0,
		"agent_price1": 0, "agent_price2": 0, "agent_price3": 0, "agent_price_limit": 0,
		"description_sync": 0, "name_sync": 0, "parent_id": 0, "cost_price": 0,
		"add_type": 1, "add_rate": 0, "add_price": 0,
		"extend": map[string]any{
			"instructions": "<p><br></p>", "stock_notice": 0, "lock_card": 0,
			"limit_count": 1, "limit_count_max": 0, "show_stock_type": 0,
			"send_order": 0, "query_password_status": 0,
		},
	}
	if err := c.merchantPost(ctx, "/merchantApi/Goods/update", body, &out); err != nil {
		return 0, "", err
	}
	return out.ID, out.GoodsKey, nil
}

// CardAdd 导入卡密（一行一张）。
func (c *Client) CardAdd(ctx context.Context, goodsID int64, content string) error {
	return c.merchantPost(ctx, "/merchantApi/GoodsCardStorage/add", map[string]any{
		"goods_id": goodsID, "content": content, "first": 0, "remove_repeat": 0,
	}, nil)
}

// cardAddBatch 上游单次导入上限（1w 张/批）。
const cardAddBatch = int64(10000)

// CardAddN 批量导入 n 张随机卡密，每次 1 万张分批。
func (c *Client) CardAddN(ctx context.Context, goodsID, n int64) error {
	if n <= 0 || n > 1_000_000 {
		return fmt.Errorf("补库存数量超出限制: %d", n)
	}
	for left := n; left > 0; {
		b := left
		if b > cardAddBatch {
			b = cardAddBatch
		}
		if err := c.CardAdd(ctx, goodsID, RandCards(b)); err != nil {
			return err
		}
		left -= b
	}
	return nil
}

// StockLock 获取库存全局锁（调用方负责释放），确保补库存/下单串行。
func (c *Client) StockLock() func() {
	c.stockMu.Lock()
	return c.stockMu.Unlock
}

// EnsureStock 补库存到 target 张（调用前需持有 StockLock）。
func (c *Client) EnsureStock(ctx context.Context, goodsID, target int64) (int64, error) {
	_, _, stock, err := c.GoodsInfo(ctx, goodsID)
	if err != nil {
		return 0, err
	}
	if stock < target {
		if err := c.CardAddN(ctx, goodsID, target-stock); err != nil {
			return stock, err
		}
		if _, _, stock, err = c.GoodsInfo(ctx, goodsID); err != nil {
			return target, nil
		}
	}
	return stock, nil
}

// ---------- 买家接口（无鉴权） ----------

// Channel 支付通道。
type Channel struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Code         string `json:"code"`
	ShowName     string `json:"show_name"`
	Status       int64  `json:"status"`
	CustomStatus int64  `json:"custom_status"`
	Paytype      struct {
		Name string `json:"name"`
	} `json:"paytype"`
}

// EPayType 上游通道名映射到易支付渠道标识；无法识别时返回空。
func (ch Channel) EPayType() string {
	n := strings.ToLower(ch.Name + " " + ch.ShowName + " " + ch.Code + " " + ch.Paytype.Name)
	if strings.Contains(n, "支付宝") || strings.Contains(n, "alipay") {
		return "alipay"
	}
	if strings.Contains(n, "微信") || strings.Contains(n, "weixin") || strings.Contains(n, "wxpay") || strings.Contains(n, "wechat") {
		return "wxpay"
	}
	return ""
}

// PayChannel 选择店铺支付通道：优先使用 prefer（wxpay/alipay）匹配的已启用通道；
// 上游没有对应通道时依次回退到微信、支付宝、第一个已启用通道。通道列表缓存 10 分钟。
func (c *Client) PayChannel(ctx context.Context, shop, prefer string) (Channel, error) {
	list, err := c.payChannels(ctx, shop)
	if err != nil {
		return Channel{}, err
	}
	prefer = strings.ToLower(strings.TrimSpace(prefer))
	if prefer != "" {
		for _, ch := range list {
			if ch.EPayType() == prefer {
				return ch, nil
			}
		}
	}
	for _, fallback := range []string{"wxpay", "alipay"} {
		for _, ch := range list {
			if ch.EPayType() == fallback {
				return ch, nil
			}
		}
	}
	return list[0], nil
}

// payChannels 拉取并缓存店铺已启用通道（同一店铺缓存 10 分钟）。
func (c *Client) payChannels(ctx context.Context, shop string) ([]Channel, error) {
	c.mu.Lock()
	if shop == c.channelsShop && len(c.channels) > 0 && time.Now().Unix()-c.channelsAt < 600 {
		cached := append([]Channel(nil), c.channels...)
		c.mu.Unlock()
		return cached, nil
	}
	c.mu.Unlock()
	var raw []Channel
	if err := c.post(ctx, "/shopApi/Shop/getUserChannel", map[string]any{"token": shop}, "", &raw); err != nil {
		if strings.Contains(err.Error(), "Attempt to read property") {
			return nil, &apiError{"上游店铺支付通道未开通"}
		}
		return nil, err
	}
	list := make([]Channel, 0, len(raw))
	for _, ch := range raw {
		if ch.Status == 1 && ch.CustomStatus == 1 {
			list = append(list, ch)
		}
	}
	if len(list) == 0 {
		return nil, &apiError{"上游没有可用的支付通道"}
	}
	c.mu.Lock()
	c.channels, c.channelsAt, c.channelsShop = append([]Channel(nil), list...), time.Now().Unix(), shop
	c.mu.Unlock()
	return list, nil
}

// PayOrderResult 上游下单结果。
type PayOrderResult struct {
	TradeNo     string
	TotalAmount int64 // 分
	PayURL      string
}

// CreateOrder 上游买家下单，返回平台订单号与收银台地址。
func (c *Client) CreateOrder(ctx context.Context, goodsKey string, quantity, channelID int64, contact, queryPwd string) (PayOrderResult, error) {
	var raw struct {
		TradeNo     string  `json:"trade_no"`
		TotalAmount float64 `json:"total_amount"`
		PayURL      string  `json:"payurl"`
	}
	err := c.post(ctx, "/shopApi/Pay/order", map[string]any{
		"goods_key": goodsKey, "quantity": quantity, "coupon_code": "",
		"channel_id": channelID, "contact": contact, "query_password": queryPwd,
		"select_cards_ids": []any{},
		"extend":           map[string]any{"juuid": randHex(12)},
	}, "", &raw)
	if err != nil {
		return PayOrderResult{}, err
	}
	return PayOrderResult{TradeNo: raw.TradeNo, TotalAmount: yuanFen(raw.TotalAmount), PayURL: raw.PayURL}, nil
}

// FetchQRCode 提取收银台二维码内容，兼容两类上游收银台：
// 1. 微信等通用收银页：generateQrcode?str= 编码最终支付地址；
// 2. 支付宝电脑收款：catfk 先输出自动提交表单，POST 到支付宝网关后从收银页提取 qrCode。
// 都失败时回退到 /payApi/ 收银页 URL（扫码打开后仍可继续跳转支付）。
func (c *Client) FetchQRCode(ctx context.Context, tradeNo string) (string, error) {
	jar, _ := cookiejar.New(nil)
	cli := c.newHTTPClient(jar)
	alipayCli := c.newDirectHTTPClient(jar)
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/shopApi/Pay/payment?trade_no="+tradeNo, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", ua)
	resp, err := cli.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取收银台页面失败: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if err != nil {
		return "", err
	}
	if m := genQrStrRe.FindSubmatch(body); len(m) == 2 {
		if s := urlUnescapeMulti(string(m[1])); s != "" {
			return s, nil
		}
	}
	if action, form, ok := parseAlipayForm(body); ok {
		if u, parseErr := url.Parse(action); parseErr == nil && !u.IsAbs() {
			if baseURL, baseErr := url.Parse(c.base); baseErr == nil {
				action = baseURL.ResolveReference(u).String()
			}
		}
		if detail, qrErr := fetchAlipayQRCode(ctx, alipayCli, action, form, ua); qrErr == nil && detail.Code != "" {
			c.rememberAlipayQR(tradeNo, detail)
			return detail.Code, nil
		} else if qrErr != nil {
			return "", qrErr
		}
	}
	return "", fmt.Errorf("收银台页面未找到直连支付二维码")
}

type alipayQR struct {
	Code          string
	RenewalURL    string
	Referer       string
	ExpirySeconds int
}

// QRCodeDetails 是收银台续码需要的二维码内容和有效期。
type QRCodeDetails struct {
	Code          string
	ExpirySeconds int
}

func (c *Client) rememberAlipayQR(tradeNo string, detail alipayQR) {
	if detail.RenewalURL == "" {
		return
	}
	c.mu.Lock()
	if c.qrMeta == nil {
		c.qrMeta = map[string]alipayQRMeta{}
	}
	c.qrMeta[tradeNo] = alipayQRMeta{RenewalURL: detail.RenewalURL, Referer: detail.Referer, At: time.Now().Unix(), ExpirySeconds: detail.ExpirySeconds}
	for k, v := range c.qrMeta {
		if time.Now().Unix()-v.At > 3600 {
			delete(c.qrMeta, k)
		}
	}
	c.mu.Unlock()
}

// RefreshQRCode 优先走支付宝收银页自身的续码接口；会话失效后再完整重取上游收银台。
func (c *Client) RefreshQRCode(ctx context.Context, tradeNo string) (string, error) {
	detail, err := c.RefreshQRCodeDetails(ctx, tradeNo)
	return detail.Code, err
}

// RefreshQRCodeDetails 同 RefreshQRCode，并返回本次二维码的有效秒数。
func (c *Client) RefreshQRCodeDetails(ctx context.Context, tradeNo string) (QRCodeDetails, error) {
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"
	c.mu.Lock()
	meta, ok := c.qrMeta[tradeNo]
	c.mu.Unlock()
	if ok && time.Now().Unix()-meta.At < 1800 {
		cli := c.newDirectHTTPClient(nil)
		if detail, err := requestAlipayQRRenewal(ctx, cli, meta.RenewalURL, meta.Referer, ua); err == nil && detail.Code != "" {
			detail.RenewalURL = meta.RenewalURL
			detail.Referer = meta.Referer
			c.rememberAlipayQR(tradeNo, detail)
			return QRCodeDetails{Code: detail.Code, ExpirySeconds: detail.ExpirySeconds}, nil
		}
	}
	qr, err := c.FetchQRCode(ctx, tradeNo)
	if err != nil {
		return QRCodeDetails{}, err
	}
	c.mu.Lock()
	meta = c.qrMeta[tradeNo]
	c.mu.Unlock()
	return QRCodeDetails{Code: qr, ExpirySeconds: meta.ExpirySeconds}, nil
}

var (
	genQrStrRe   = regexp.MustCompile(`generateQrcode\.html\?str=([^"'&\s]+)`)
	formActionRe = regexp.MustCompile(`(?is)<form\b[^>]*\baction\s*=\s*["']([^"']+)`)
	inputTagRe   = regexp.MustCompile(`(?is)<input\b[^>]*>`)
	htmlAttrRe   = regexp.MustCompile(`(?is)([a-zA-Z0-9_-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	qrAlipayRe   = regexp.MustCompile(`https://qr\.alipay\.com/[A-Za-z0-9]+`)
	mobileQrRe   = regexp.MustCompile(`mobilecodec\.alipay\.com/show\.htm\?code=([A-Za-z0-9]+)`)
)

// parseAlipayForm 解析 catfk 支付宝收银页的自动提交表单。
func parseAlipayForm(body []byte) (string, url.Values, bool) {
	if !bytes.Contains(bytes.ToLower(body), []byte("alipay")) {
		return "", nil, false
	}
	m := formActionRe.FindSubmatch(body)
	if len(m) != 2 {
		return "", nil, false
	}
	action := html.UnescapeString(string(m[1]))
	form := url.Values{}
	for _, tag := range inputTagRe.FindAll(body, -1) {
		attrs := htmlAttrs(string(tag))
		name := attrs["name"]
		if name != "" && name != "submit" {
			form.Set(name, attrs["value"])
		}
	}
	if len(form) == 0 {
		return "", nil, false
	}
	return action, form, true
}

func htmlAttrs(tag string) map[string]string {
	attrs := map[string]string{}
	for _, m := range htmlAttrRe.FindAllStringSubmatch(tag, -1) {
		value := m[2]
		if m[3] != "" {
			value = m[3]
		}
		attrs[strings.ToLower(m[1])] = html.UnescapeString(value)
	}
	return attrs
}

// fetchAlipayQRCode 提交支付宝网关表单并从收银页提取二维码 URL。
func fetchAlipayQRCode(ctx context.Context, cli *http.Client, action string, form url.Values, ua string) (alipayQR, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, action, strings.NewReader(form.Encode()))
	if err != nil {
		return alipayQR{}, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := cli.Do(req)
	if err != nil {
		return alipayQR{}, fmt.Errorf("收银台跳转失败: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if err != nil {
		return alipayQR{}, err
	}
	out := alipayQR{RenewalURL: extractInputValue(body, "qrRenewalURL")}
	out.ExpirySeconds, _ = strconv.Atoi(extractInputValue(body, "qrExpirySeconds"))
	if resp.Request != nil && resp.Request.URL != nil {
		out.Referer = resp.Request.URL.String()
	}
	if qr := extractQRCodeInput(body); qr != "" {
		out.Code = qr
		return out, nil
	}
	if m := qrAlipayRe.FindSubmatch(body); len(m) == 1 {
		out.Code = string(m[0])
		return out, nil
	}
	if detail, renewErr := renewAlipayQRCode(ctx, cli, body, out.Referer, ua); renewErr == nil && detail.Code != "" {
		out.Code = detail.Code
		if detail.ExpirySeconds > 0 {
			out.ExpirySeconds = detail.ExpirySeconds
		}
		return out, nil
	}
	if qr := extractMobileQRCode(body); qr != "" {
		out.Code = qr
		return out, nil
	}
	return alipayQR{}, fmt.Errorf("支付宝收银页未找到二维码")
}

// extractQRCodeInput 从 HTML input[name=qrCode] 中提取 value（属性顺序不敏感）。
func extractQRCodeInput(body []byte) string {
	return extractInputValue(body, "qrCode")
}

func extractInputValue(body []byte, name string) string {
	for _, tag := range inputTagRe.FindAll(body, -1) {
		attrs := htmlAttrs(string(tag))
		if strings.EqualFold(attrs["name"], name) && attrs["value"] != "" {
			return attrs["value"]
		}
	}
	return ""
}

// extractMobileQRCode 用支付宝二维码图片地址里的 code 还原扫码内容。
func extractMobileQRCode(body []byte) string {
	if m := mobileQrRe.FindSubmatch(body); len(m) == 2 {
		return "https://qr.alipay.com/" + string(m[1])
	}
	return ""
}

// renewAlipayQRCode 收银页未直接嵌入 qrCode 时，调页面暴露的续码接口取新码。
func renewAlipayQRCode(ctx context.Context, cli *http.Client, body []byte, referer, ua string) (alipayQR, error) {
	renewalURL := extractInputValue(body, "qrRenewalURL")
	if renewalURL == "" {
		return alipayQR{}, fmt.Errorf("支付宝收银页未找到续码地址")
	}
	return requestAlipayQRRenewal(ctx, cli, renewalURL, referer, ua)
}

func requestAlipayQRRenewal(ctx context.Context, cli *http.Client, renewalURL, referer, ua string) (alipayQR, error) {
	if u, err := url.Parse(renewalURL); err == nil && !u.IsAbs() && referer != "" {
		if baseURL, baseErr := url.Parse(referer); baseErr == nil {
			renewalURL = baseURL.ResolveReference(u).String()
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, renewalURL, nil)
	if err != nil {
		return alipayQR{}, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return alipayQR{}, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if err != nil {
		return alipayQR{}, err
	}
	var out struct {
		QRCode        string `json:"qrCode"`
		QRImgURL      string `json:"qrImgUrl"`
		ExpirySeconds int    `json:"qrExpirySeconds"`
		Succ          bool   `json:"succ"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || !out.Succ {
		return alipayQR{}, fmt.Errorf("支付宝续码失败")
	}
	detail := alipayQR{Code: out.QRCode, ExpirySeconds: out.ExpirySeconds}
	if detail.Code != "" {
		return detail, nil
	}
	if qr := extractMobileQRCode([]byte(out.QRImgURL)); qr != "" {
		detail.Code = qr
		return detail, nil
	}
	return alipayQR{}, fmt.Errorf("支付宝续码未返回二维码")
}

// urlUnescapeMulti 多重 URL 解码（上游收银页 str 参数被编码了多次）。
func urlUnescapeMulti(s string) string {
	for i := 0; i < 3 && strings.Contains(s, "%"); i++ {
		d, err := url.PathUnescape(s)
		if err != nil || d == s {
			break
		}
		s = d
	}
	return s
}

// OrderPaid 上游订单是否已支付（Pay/query：未支付 code=0，已支付 code=1）。
func (c *Client) OrderPaid(ctx context.Context, tradeNo string) (bool, error) {
	raw, err := c.postRaw(ctx, "/shopApi/Pay/query", map[string]any{"trade_no": tradeNo})
	if err != nil {
		return false, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return false, err
	}
	return env.Code == 1, nil
}

// OrderCards 已支付订单交付的卡密列表。
func (c *Client) OrderCards(ctx context.Context, tradeNo, queryPwd string) ([]string, error) {
	var out struct {
		Status   int64 `json:"status"`
		Response struct {
			Cards []string `json:"cards"`
		} `json:"response"`
	}
	if err := c.post(ctx, "/shopApi/Order/info", map[string]any{"trade_no": tradeNo, "query_password": queryPwd, "dump": 1}, "", &out); err != nil {
		return nil, err
	}
	return out.Response.Cards, nil
}

// MerchantOrder 商户侧订单详情（不受买家订单查询安全限制影响）。
type MerchantOrder struct {
	Status int64    // 0 未付款 1 已付款 2 已关闭 3 已退款
	Cards  []string // 卡密商品已发货内容；非卡密/未发货为空
}

// MerchantOrderInfo 查询商户侧订单状态与卡密。response 在未支付/非卡密订单里
// 可能是 null 或其它结构，单独二次解码，避免响应结构差异影响支付状态判断。
func (c *Client) MerchantOrderInfo(ctx context.Context, tradeNo string) (MerchantOrder, error) {
	var raw struct {
		Status   int64           `json:"status"`
		Response json.RawMessage `json:"response"`
	}
	if err := c.merchantPost(ctx, "/merchantApi/Order/orderInfo", map[string]any{"trade_no": tradeNo}, &raw); err != nil {
		return MerchantOrder{}, err
	}
	out := MerchantOrder{Status: raw.Status}
	if len(raw.Response) > 0 && string(raw.Response) != "null" {
		var resp struct {
			Cards []string `json:"cards"`
		}
		if err := json.Unmarshal(raw.Response, &resp); err == nil {
			out.Cards = resp.Cards
		}
	}
	return out, nil
}

// WalletInfo 商户钱包（可提现/冻结，分）。
func (c *Client) WalletInfo(ctx context.Context) (availableFen, frozenFen int64, err error) {
	var out struct {
		Platform struct {
			AvailableMoney float64 `json:"available_money"`
			FreezeMoney    float64 `json:"freeze_money"`
		} `json:"platform"`
	}
	if err := c.merchantPost(ctx, "/merchantApi/wallet/info", map[string]any{}, &out); err != nil {
		return 0, 0, err
	}
	return yuanFen(out.Platform.AvailableMoney), yuanFen(out.Platform.FreezeMoney), nil
}

// ---------- 工具 ----------

func yuanFen(y float64) int64 { return int64(math.Round(y * 100)) }

// RandContact 随机买家联系邮箱。
func RandContact() string { return "p" + randHex(10) + "@outlook.com" }

// RandQueryPwd 随机订单查询密码。
func RandQueryPwd() string { return randHex(8) }

// RandCards 生成 n 张随机唯一卡密（一行一张）。
func RandCards(n int64) string {
	var b strings.Builder
	seen := make(map[string]struct{}, n)
	for i := int64(0); i < n; {
		card := randHex(16)
		if _, ok := seen[card]; ok {
			continue
		}
		seen[card] = struct{}{}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(card)
		i++
	}
	return b.String()
}

func randHex(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		for i := range raw {
			raw[i] = byte(time.Now().UnixNano() >> (i % 8))
		}
	}
	const digits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = digits[raw[i]%16]
	}
	return string(b)
}
