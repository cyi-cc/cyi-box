package service

import (
	"bytes"
	"html/template"
	"strings"
	"testing"
)

func TestCashierTemplateRendersQRRefresh(t *testing.T) {
	var buf bytes.Buffer
	err := cashierTmpl.Execute(&buf, cashierPageData{
		TradeNo: "P-test", Money: "0.01", QRDataURL: "data:image/png;base64,x",
		ExpiredAt: 1, Channel: "alipay", ChannelName: "支付宝", ChannelBadge: "支", ChannelColor: "#1677ff",
	})
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		`var CHANNEL = "alipay";`,
		"/api/cashier-qrcode?trade_no=",
		`id="qrimg"`,
		"setInterval(refreshQR, 10000)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("cashier template missing %q", want)
		}
	}
}

func TestQRImageURLUsesAlipayOfficialImage(t *testing.T) {
	got := qrImageURL("alipay", "https://qr.alipay.com/upx0test")
	want := template.URL("https://mobilecodec.alipay.com/show.htm?code=upx0test&picSize=256")
	if got != want {
		t.Fatalf("official qr image = %q, want %q", got, want)
	}
}

func TestQRDataURL(t *testing.T) {
	if got := qrDataURL("https://qr.alipay.com/upx0test"); !strings.HasPrefix(string(got), "data:image/png;base64,") {
		t.Fatalf("unexpected qr data url %q", got)
	}
	if got := qrDataURL(""); got != "" {
		t.Fatalf("empty qr data url = %q", got)
	}
}
