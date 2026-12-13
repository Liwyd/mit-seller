package bot

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Liwyd/mit-seller/internal/db"
	"github.com/Liwyd/mit-seller/internal/panels"
	"github.com/Liwyd/mit-seller/internal/tg"
)

// ---------------------------------------------------------------------------
// The tag a receipt carries

func TestPaymentTagForRenewalAndExtraVolume(t *testing.T) {
	const buyer = "42"
	for _, tc := range []struct {
		name       string
		tow, one   string
		invoice    bool // the buyer owns the service (the lookup finds a row)
		product    bool // the product exists at the service's location
		wantInvoQ  bool // an invoice lookup is expected at all
		wantProdQ  bool
		wantSvcArg string
		want       string
	}{
		{"renewal", stateRenew, "svc1|c1", true, true, true, true, "svc1", "renew|svc1|c1"},
		{"renewal of a service that is not the buyer's", stateRenew, "svc1|c1", false, true, true, false, "svc1", "0|0"},
		{"renewal of a product that was deleted", stateRenew, "svc1|c1", true, false, true, true, "svc1", "0|0"},
		{"renewal state without a code", stateRenew, "svc1", false, false, false, false, "", "0|0"},
		{"renewal state with an empty code", stateRenew, "svc1|", false, false, false, false, "", "0|0"},
		{"renewal state with a service name holding the separator", stateRenew, "a|b|c", false, false, false, false, "", "0|0"},
		{"renewal state that is only a product code", stateRenew, "c1", false, false, false, false, "", "0|0"},
		{"extra volume", stateExtraVolume, "svc1|5", true, false, true, false, "svc1", "extravol|svc1|5"},
		{"extra volume on a service that is not the buyer's", stateExtraVolume, "svc1|5", false, false, true, false, "svc1", "0|0"},
		{"extra volume of nothing", stateExtraVolume, "svc1|0", false, false, false, false, "", "0|0"},
		{"extra volume that is negative", stateExtraVolume, "svc1|-3", false, false, false, false, "", "0|0"},
		{"extra volume that is not a number", stateExtraVolume, "svc1|abc", false, false, false, false, "", "0|0"},
		{"extra volume that is fractional", stateExtraVolume, "svc1|5.5", false, false, false, false, "", "0|0"},
		{"extra volume written with a leading zero", stateExtraVolume, "svc1|05", false, false, false, false, "", "0|0"},
		{"extra volume beyond any real purchase", stateExtraVolume, "svc1|99999999999999999999", false, false, false, false, "", "0|0"},
		{"stale state naming a renewal under a plain top-up", "0", "svc1|c1", false, false, false, false, "", "0|0"},
		{"stale state naming a renewal after the purchase flow", "svc1", "svc1|c1", false, false, false, false, "", "0|0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqldb, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer sqldb.Close()
			d := &db.DB{DB: sqldb}
			if tc.wantInvoQ {
				// the lookup is bound to the buyer: a service of someone else
				// is simply not found
				rows := sqlmock.NewRows([]string{"id_invoice", "username", "Service_location"})
				if tc.invoice {
					rows.AddRow("inv1", "svc1", "panel-A")
				}
				mock.ExpectQuery(`SELECT \* FROM invoice WHERE username = \? AND id_user = \?`).
					WithArgs(tc.wantSvcArg, buyer).WillReturnRows(rows)
			}
			if tc.wantProdQ {
				rows := sqlmock.NewRows([]string{"code_product"})
				if tc.product {
					rows.AddRow("c1")
				}
				mock.ExpectQuery(`SELECT \* FROM product WHERE \(Location = \? OR location = '/all'\) AND code_product = \?`).
					WithArgs("panel-A", "c1").WillReturnRows(rows)
			}
			user := db.Row{"Processing_value_tow": {S: tc.tow}, "Processing_value_one": {S: tc.one}}
			if got := paymentTag(d, user, buyer); got != tc.want {
				t.Errorf("paymentTag = %q, want %q", got, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Payment_report.invoice is 300 characters wide. A tag that does not fit would
// fail the INSERT and the receipt would never be recorded, so it has to fall
// back to a plain top-up instead.
func TestPaymentTagTooLongForTheColumnIsATopUp(t *testing.T) {
	long := strings.Repeat("s", 200)
	code := strings.Repeat("c", 150)
	f := &fakeSQL{}
	sqldb := sql.OpenDB(f)
	defer sqldb.Close()
	f.query([]string{"id_invoice", "username", "Service_location"}, `FROM invoice`, []driver.Value{"inv1", long, "panel-A"})
	f.query([]string{"code_product"}, `FROM product`, []driver.Value{code})
	user := db.Row{"Processing_value_tow": {S: stateRenew}, "Processing_value_one": {S: long + "|" + code}}
	if got := paymentTag(&db.DB{DB: sqldb}, user, "42"); got != "0|0" {
		t.Fatalf("paymentTag = %q, want 0|0", got)
	}
}

// ---------------------------------------------------------------------------
// A payment that was made to renew a service or buy extra volume

const (
	apBuyer   = "42"
	apAdmin   = "900"
	apChannel = "-1001"
	apSvc     = "svc1"
)

type sentMsg struct{ chat, text string }

// afterPay is a bot whose database answers by pattern (and remembers what was
// written), whose Telegram and whose Mit panel are local servers that record
// what they were asked.
type afterPay struct {
	b *Bot
	f *fakeSQL

	mu     sync.Mutex
	sent   []sentMsg // sendMessage only
	panelQ []string  // "METHOD path" of every call the panel received
	bodies map[string]string

	modifyReply string // what the panel answers to the change of the user
	userReply   string // what the panel answers when the service is read
}

func newAfterPay(t *testing.T) *afterPay {
	t.Helper()
	a := &afterPay{f: &fakeSQL{}, bodies: map[string]string{}, modifyReply: `{"success":true}`,
		userReply: `{"username":"` + apSvc + `","status":"active","expire":0,"data_limit":1073741824}`}

	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			a.mu.Lock()
			a.sent = append(a.sent, sentMsg{fmt.Sprint(p["chat_id"]), fmt.Sprint(p["text"])})
			a.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	t.Cleanup(telegram.Close)

	// Mit Panel (under /panpan) and the Marzban behind it (/api)
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		a.mu.Lock()
		a.panelQ = append(a.panelQ, key)
		a.bodies[key] = string(body)
		reply, user := a.modifyReply, a.userReply
		a.mu.Unlock()
		switch key {
		case "POST /panpan/login":
			_, _ = w.Write([]byte(`{"data":{"access_token":"t"}}`))
		case "POST /api/admin/token":
			_, _ = w.Write([]byte(`{"access_token":"d"}`))
		case "GET /api/user/" + apSvc:
			_, _ = w.Write([]byte(user))
		case "PUT /panpan/admin/user/" + apSvc + "/reset":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "PUT /panpan/admin/user/" + apSvc:
			_, _ = w.Write([]byte(reply))
		default:
			t.Errorf("unexpected panel call %s", key)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(panel.Close)

	sqldb := sql.OpenDB(a.f)
	t.Cleanup(func() { sqldb.Close() })
	d := &db.DB{DB: sqldb}
	a.b = &Bot{DB: d, PM: panels.New(d), TG: tg.New("test", telegram.URL, ""), Log: log.New(io.Discard, "", 0)}

	f := a.f
	f.query([]string{"id"}, `FROM .?setting`, []driver.Value{"1"}) // Channel_Report is set per test, see settingRow
	f.query([]string{"id_admin"}, `FROM .?admin`, []driver.Value{apAdmin})
	f.query([]string{"id", "username", "Balance", "number"}, `FROM .?user`, []driver.Value{apBuyer, "mmd", "70000", "0912"})
	f.query([]string{"id_invoice", "id_user", "username", "Service_location", "Status"}, `FROM .?invoice.? WHERE .?username`,
		[]driver.Value{"inv1", apBuyer, apSvc, "panel-A", "active"})
	f.query([]string{"id", "name_panel", "type", "url_panel", "username_panel", "password_panel", "datelogin",
		"marzban_url_direct", "marzban_username_direct", "marzban_password_direct", "inboundid"}, `FROM .?marzban_panel`,
		[]driver.Value{"1", "panel-A", "mit", panel.URL + "/panpan", "u", "p", "", panel.URL, "mu", "mp", "0"})
	f.query([]string{"code_product", "name_product", "price_product", "Volume_constraint", "Service_time"}, `FROM product`,
		[]driver.Value{"c1", "plan", "50000", "10", "30"})
	return a
}

// settingRow answers the setting query with the report channel and the given
// price per extra GB.
func (a *afterPay) settingRow(extraVolume string) {
	a.f.answers = append([]*fakeAnswer{{
		re:   regexp.MustCompile(`FROM .?setting`),
		cols: []string{"id", "Channel_Report", "Extra_volume"},
		rows: [][]driver.Value{{"1", apChannel, extraVolume}},
	}}, a.f.answers...)
}

// receipt answers the Payment_report query with a waiting card-to-card receipt.
func (a *afterPay) receipt(order, amount, tag string) {
	a.f.answers = append([]*fakeAnswer{{
		re:   regexp.MustCompile(`FROM .?Payment_report`),
		cols: []string{"id_order", "id_user", "price", "payment_Status", "Payment_Method", "invoice"},
		rows: [][]driver.Value{{order, apBuyer, amount, "waiting", "cart to cart", tag}},
	}}, a.f.answers...)
}

// noRow makes the statements matching re find nothing.
func (a *afterPay) noRow(re string) {
	a.f.answers = append([]*fakeAnswer{{re: regexp.MustCompile(re), cols: []string{"x"}}}, a.f.answers...)
}

func (a *afterPay) said(chat string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.sent {
		if m.chat == chat {
			out = append(out, m.text)
		}
	}
	return strings.Join(out, "\n---\n")
}

func (a *afterPay) panelCalls(call string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, q := range a.panelQ {
		if q == call {
			n++
		}
	}
	return n
}

// panelWrites is every call that changed something on the panel: anything but
// logging in and reading the service.
func (a *afterPay) panelWrites() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, q := range a.panelQ {
		if q == "POST /panpan/login" || q == "POST /api/admin/token" || q == "GET /api/user/"+apSvc {
			continue
		}
		out = append(out, q)
	}
	return out
}

// ran is the statements matching re, in order.
func (a *afterPay) ran(t *testing.T, re string, want int) []string {
	t.Helper()
	got := a.f.ran(re)
	if len(got) != want {
		t.Fatalf("statements matching %q: got %d, want %d\nall statements:\n%s", re, len(got), want, strings.Join(a.f.log, "\n"))
	}
	return got
}

// indexOf is the position of the n-th statement matching re in the log.
func (a *afterPay) indexOf(t *testing.T, re string, n int) int {
	t.Helper()
	r := regexp.MustCompile(re)
	seen := 0
	for i, l := range a.f.log {
		if r.MatchString(l) {
			if seen == n {
				return i
			}
			seen++
		}
	}
	t.Fatalf("no statement #%d matching %q in:\n%s", n, re, strings.Join(a.f.log, "\n"))
	return -1
}

const (
	reCredit     = `UPDATE user SET Balance = Balance \+ \? WHERE id = \? `
	reDebit      = `UPDATE user SET Balance = Balance - \? WHERE id = \? AND Balance >= \? `
	rePaid       = "UPDATE `Payment_report` SET `payment_Status` = \\? WHERE `id_order` = \\? paid\\|"
	reInvActive  = "UPDATE `invoice` SET `Status` = \\? WHERE `id_invoice` = \\? active\\|inv1"
	phraseCharge = "به کیف پول شما واریز گردید"
)

func firstWords(s string, n int) string {
	r := []rune(strings.Split(s, "\n")[0])
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// A renewal whose wallet was short: the customer paid the difference, the
// payment is approved, and the service is renewed with the wallet, which ends
// up as it was before the customer started.
func TestDirectPaymentRenewTagRenewsTheService(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.receipt("ord1", "30000", "renew|"+apSvc+"|c1")

	if !a.b.DirectPayment("ord1", nil) {
		t.Fatal("DirectPayment reported that nothing moved")
	}

	// credit, then mark paid, then spend
	credit := a.ran(t, reCredit, 1)
	if !strings.HasSuffix(credit[0], " 30000|"+apBuyer) {
		t.Fatalf("credit = %q", credit[0])
	}
	a.ran(t, rePaid, 1)
	debit := a.ran(t, reDebit, 1)
	if !strings.HasSuffix(debit[0], " 50000|"+apBuyer+"|50000") {
		t.Fatalf("debit = %q", debit[0])
	}
	if !(a.indexOf(t, reCredit, 0) < a.indexOf(t, rePaid, 0) && a.indexOf(t, rePaid, 0) < a.indexOf(t, reDebit, 0)) {
		t.Fatalf("credit, paid, debit are out of order:\n%s", strings.Join(a.f.log, "\n"))
	}
	a.ran(t, reInvActive, 1)
	// nothing was given back
	a.ran(t, `Balance = Balance \+`, 1)

	// the panel was reset and changed once each
	if n := a.panelCalls("PUT /panpan/admin/user/" + apSvc + "/reset"); n != 1 {
		t.Fatalf("reset calls = %d", n)
	}
	if n := a.panelCalls("PUT /panpan/admin/user/" + apSvc); n != 1 {
		t.Fatalf("modify calls = %d", n)
	}

	// the customer hears the renewal, not "your wallet was charged"
	said := a.said(apBuyer)
	if !strings.Contains(said, firstWords(T("users.extend.thanks"), 20)) {
		t.Fatalf("customer was not told the renewal is done: %q", said)
	}
	if strings.Contains(said, phraseCharge) {
		t.Fatalf("customer was also sent the wallet-charged message: %q", said)
	}
	if got := a.said(apChannel); !strings.Contains(got, firstWords(T("Admin.Report.extend"), 20)) {
		t.Fatalf("report channel was not told: %q", got)
	}
	if got := a.said(apAdmin); got != "" {
		t.Fatalf("admins were told of a success: %q", got)
	}
}

// The panel says no: what was taken is given back, and the customer and the
// admins are told. The payment itself stays applied.
func TestDirectPaymentRenewTagPanelRefused(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.receipt("ord1", "30000", "renew|"+apSvc+"|c1")
	a.modifyReply = `{"success":false,"detail":"Insufficient traffic"}`

	if !a.b.DirectPayment("ord1", nil) {
		t.Fatal("DirectPayment must report the money as moved: it is in the wallet")
	}
	a.ran(t, rePaid, 1)
	a.ran(t, reDebit, 1)
	// the credit of the payment and the give-back of the price
	both := a.ran(t, `Balance = Balance \+`, 2)
	if !strings.HasSuffix(both[0], " 30000|"+apBuyer) || !strings.HasSuffix(both[1], " 50000|"+apBuyer) {
		t.Fatalf("credit and refund = %v", both)
	}
	a.ran(t, reInvActive, 0)

	said := a.said(apBuyer)
	if !strings.Contains(said, firstWords(T("users.moeny.renew_failed_wallet"), 20)) || !strings.Contains(said, "30,000") {
		t.Fatalf("customer was not told the money is in the wallet: %q", said)
	}
	if strings.Contains(said, firstWords(T("users.extend.thanks"), 20)) || strings.Contains(said, phraseCharge) {
		t.Fatalf("customer was told something false: %q", said)
	}
	if got := a.said(apAdmin); !strings.Contains(got, "Insufficient traffic") || !strings.Contains(got, apSvc) {
		t.Fatalf("admin was not told why: %q", got)
	}
	if got := a.said(apChannel); got != "" {
		t.Fatalf("a failed renewal was reported as a sale: %q", got)
	}
}

// Whatever else is wrong at approval, the wallet is credited and nothing is
// spent: no debit, no panel call, the customer and the admins are told.
func TestDirectPaymentRenewTagFailuresLeaveTheMoneyInTheWallet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(a *afterPay)
		reason string
	}{
		{"the service is gone or is someone else's", func(a *afterPay) { a.noRow(`FROM .?invoice.? WHERE .?username`) }, errServiceGone.Error()},
		{"the panel was removed", func(a *afterPay) { a.noRow(`FROM .?marzban_panel`) }, errPanelGone.Error()},
		{"the product was deleted", func(a *afterPay) { a.noRow(`FROM product`) }, errProductGone.Error()},
		{"the wallet no longer covers the price", func(a *afterPay) { a.f.exec(`Balance = Balance - `, 0) }, errWalletShort.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAfterPay(t)
			a.settingRow("0")
			a.receipt("ord1", "30000", "renew|"+apSvc+"|c1")
			tc.setup(a)

			if !a.b.DirectPayment("ord1", nil) {
				t.Fatal("DirectPayment must report the money as moved: it is in the wallet")
			}
			a.ran(t, reCredit, 1)
			a.ran(t, rePaid, 1)
			// no refund either: when the debit was tried it did not take anything
			a.ran(t, `Balance = Balance \+`, 1)
			a.ran(t, reInvActive, 0)
			if len(a.panelQ) != 0 {
				t.Fatalf("the panel was called: %v", a.panelQ)
			}
			said := a.said(apBuyer)
			if !strings.Contains(said, firstWords(T("users.moeny.renew_failed_wallet"), 20)) {
				t.Fatalf("customer was not told: %q", said)
			}
			if got := a.said(apAdmin); !strings.Contains(got, tc.reason) {
				t.Fatalf("admin was not told %q: %q", tc.reason, got)
			}
		})
	}
}

// A tag that is not a well-formed renewal is a plain top-up, as before.
func TestDirectPaymentMalformedRenewTagIsATopUp(t *testing.T) {
	for _, tag := range []string{"renew|" + apSvc, "renew|" + apSvc + "|c1|x", "renew", "extravol|" + apSvc, "0|0", ""} {
		t.Run(tag, func(t *testing.T) {
			a := newAfterPay(t)
			a.settingRow("0")
			a.receipt("ord1", "30000", tag)
			if !a.b.DirectPayment("ord1", nil) {
				t.Fatal("not credited")
			}
			a.ran(t, reCredit, 1)
			a.ran(t, reDebit, 0)
			if len(a.panelQ) != 0 {
				t.Fatalf("the panel was called: %v", a.panelQ)
			}
			if said := a.said(apBuyer); !strings.Contains(said, phraseCharge) {
				t.Fatalf("customer was not told the wallet was charged: %q", said)
			}
		})
	}
}

func TestDirectPaymentExtraVolumeTagAddsTheVolume(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("1000")
	a.receipt("ord1", "5000", "extravol|"+apSvc+"|5")

	if !a.b.DirectPayment("ord1", nil) {
		t.Fatal("DirectPayment reported that nothing moved")
	}
	credit := a.ran(t, reCredit, 1)
	if !strings.HasSuffix(credit[0], " 5000|"+apBuyer) {
		t.Fatalf("credit = %q", credit[0])
	}
	debit := a.ran(t, reDebit, 1)
	if !strings.HasSuffix(debit[0], " 5000|"+apBuyer+"|5000") {
		t.Fatalf("debit = %q", debit[0])
	}
	a.ran(t, `Balance = Balance \+`, 1)
	if !(a.indexOf(t, reCredit, 0) < a.indexOf(t, rePaid, 0) && a.indexOf(t, rePaid, 0) < a.indexOf(t, reDebit, 0)) {
		t.Fatalf("credit, paid, debit are out of order:\n%s", strings.Join(a.f.log, "\n"))
	}
	if n := a.panelCalls("PUT /panpan/admin/user/" + apSvc); n != 1 {
		t.Fatalf("modify calls = %d", n)
	}
	// the 1 GiB the service had plus the 5 GiB bought
	if body := a.bodies["PUT /panpan/admin/user/"+apSvc]; !strings.Contains(body, `"total":6442450944`) {
		t.Fatalf("panel was sent %s", body)
	}
	said := a.said(apBuyer)
	if !strings.Contains(said, T("users.Extra_volume.extraadded")) || strings.Contains(said, phraseCharge) {
		t.Fatalf("customer was told %q", said)
	}
	if got := a.said(apChannel); !strings.Contains(got, firstWords(T("Admin.Report.Extra_volume"), 20)) {
		t.Fatalf("report channel was not told: %q", got)
	}
}

func TestDirectPaymentExtraVolumeTagPanelRefused(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("1000")
	a.receipt("ord1", "5000", "extravol|"+apSvc+"|5")
	a.modifyReply = `{"success":false,"detail":"Insufficient traffic"}`

	if !a.b.DirectPayment("ord1", nil) {
		t.Fatal("DirectPayment must report the money as moved: it is in the wallet")
	}
	a.ran(t, reDebit, 1)
	both := a.ran(t, `Balance = Balance \+`, 2)
	if !strings.HasSuffix(both[0], " 5000|"+apBuyer) || !strings.HasSuffix(both[1], " 5000|"+apBuyer) {
		t.Fatalf("credit and refund = %v", both)
	}
	said := a.said(apBuyer)
	if !strings.Contains(said, firstWords(T("users.moeny.extra_failed_wallet"), 20)) || !strings.Contains(said, "5,000") {
		t.Fatalf("customer was not told: %q", said)
	}
	if strings.Contains(said, T("users.Extra_volume.extraadded")) {
		t.Fatalf("customer was told the volume was added: %q", said)
	}
	if got := a.said(apAdmin); !strings.Contains(got, "Insufficient traffic") {
		t.Fatalf("admin was not told why: %q", got)
	}
	if got := a.said(apChannel); got != "" {
		t.Fatalf("a failed purchase was reported as a sale: %q", got)
	}
}

func TestDirectPaymentExtraVolumeTagFailuresLeaveTheMoneyInTheWallet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tag    string
		setup  func(a *afterPay)
		reason string
	}{
		{"the service is gone", "extravol|" + apSvc + "|5", func(a *afterPay) { a.noRow(`FROM .?invoice.? WHERE .?username`) }, errServiceGone.Error()},
		{"the panel was removed", "extravol|" + apSvc + "|5", func(a *afterPay) { a.noRow(`FROM .?marzban_panel`) }, errPanelGone.Error()},
		{"the volume is not a whole number of GB", "extravol|" + apSvc + "|5.5", func(a *afterPay) {}, errBadVolume.Error()},
		{"the volume is zero", "extravol|" + apSvc + "|0", func(a *afterPay) {}, errBadVolume.Error()},
		{"the rate went up and the wallet no longer covers it", "extravol|" + apSvc + "|5", func(a *afterPay) { a.f.exec(`Balance = Balance - `, 0) }, errWalletShort.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAfterPay(t)
			a.settingRow("1000")
			a.receipt("ord1", "5000", tc.tag)
			tc.setup(a)
			if !a.b.DirectPayment("ord1", nil) {
				t.Fatal("DirectPayment must report the money as moved: it is in the wallet")
			}
			a.ran(t, reCredit, 1)
			a.ran(t, `Balance = Balance \+`, 1)
			// the service may be read, but nothing is written to the panel
			if w := a.panelWrites(); len(w) != 0 {
				t.Fatalf("the panel was changed: %v", w)
			}
			if said := a.said(apBuyer); !strings.Contains(said, firstWords(T("users.moeny.extra_failed_wallet"), 20)) {
				t.Fatalf("customer was not told: %q", said)
			}
			if got := a.said(apAdmin); !strings.Contains(got, tc.reason) {
				t.Fatalf("admin was not told %q: %q", tc.reason, got)
			}
		})
	}
}

// A service the panel cannot read, or one with no volume limit, is left alone:
// the new limit is the current one plus the extra, so going on would cut the
// service down to just the extra volume (or cap an unlimited one) after the
// customer paid. Nothing is debited and nothing is written to the panel.
var extraVolumeUnsafeServices = []struct {
	name, userReply string
}{
	{"the panel cannot find the service", `{"detail":"User not found"}`},
	{"the service has no volume limit", `{"username":"` + apSvc + `","status":"active","expire":0,"data_limit":0}`},
	{"the service reports no volume limit", `{"username":"` + apSvc + `","status":"active","expire":0,"data_limit":null}`},
}

func TestDirectPaymentExtraVolumeTagLeavesAServiceItCannotReadOrCap(t *testing.T) {
	for _, tc := range extraVolumeUnsafeServices {
		t.Run(tc.name, func(t *testing.T) {
			a := newAfterPay(t)
			a.settingRow("1000")
			a.receipt("ord1", "5000", "extravol|"+apSvc+"|5")
			a.userReply = tc.userReply

			if !a.b.DirectPayment("ord1", nil) {
				t.Fatal("DirectPayment must report the money as moved: it is in the wallet")
			}
			a.ran(t, reCredit, 1)
			a.ran(t, rePaid, 1)
			a.ran(t, reDebit, 0)
			a.ran(t, `Balance = Balance \+`, 1)
			if w := a.panelWrites(); len(w) != 0 {
				t.Fatalf("the panel was changed: %v", w)
			}
			said := a.said(apBuyer)
			if !strings.Contains(said, firstWords(T("users.moeny.extra_failed_wallet"), 20)) || !strings.Contains(said, "5,000") {
				t.Fatalf("customer was not told the money is in the wallet: %q", said)
			}
			if strings.Contains(said, T("users.Extra_volume.extraadded")) {
				t.Fatalf("customer was told the volume was added: %q", said)
			}
			if got := a.said(apAdmin); got == "" {
				t.Fatal("admins were not told")
			}
			if got := a.said(apChannel); got != "" {
				t.Fatalf("a failed purchase was reported as a sale: %q", got)
			}
		})
	}
}

// If the rate was switched off while the customer was paying, the volume is
// still added and nothing is taken from the wallet that was credited.
func TestDirectPaymentExtraVolumeTagWithNoRateTakesNothing(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.receipt("ord1", "5000", "extravol|"+apSvc+"|5")
	if !a.b.DirectPayment("ord1", nil) {
		t.Fatal("not applied")
	}
	a.ran(t, reCredit, 1)
	a.ran(t, reDebit, 0)
	if n := a.panelCalls("PUT /panpan/admin/user/" + apSvc); n != 1 {
		t.Fatalf("modify calls = %d", n)
	}
}

// ---------------------------------------------------------------------------
// The wallet buttons, which now run the same cores

func (a *afterPay) ctx(balance string, extraVolume string) *Ctx {
	return &Ctx{
		b: a.b, fromID: apBuyer, username: "mmd", messageID: 7, textCallback: "text",
		setting:  db.Row{"Channel_Report": {S: apChannel}, "Extra_volume": {S: extraVolume}},
		adminIDs: []string{apAdmin},
		user: db.Row{
			"Balance": {S: balance}, "Processing_value": {S: apSvc}, "Processing_value_one": {S: "c1"},
			"Processing_value_tow": {S: "0"},
		},
	}
}

func TestConfirmRenewFromTheWalletIsUnchanged(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	c := a.ctx("70000", "0")

	if c.confirmRenew("c1") {
		t.Fatal("a completed renewal lets the other handlers run, as before")
	}
	debit := a.ran(t, reDebit, 1)
	if !strings.HasSuffix(debit[0], " 50000|"+apBuyer+"|50000") {
		t.Fatalf("debit = %q", debit[0])
	}
	a.ran(t, `Balance = Balance \+`, 0)
	a.ran(t, reInvActive, 1)
	a.ran(t, `Processing_value`, 0)
	if n := a.panelCalls("PUT /panpan/admin/user/" + apSvc); n != 1 {
		t.Fatalf("modify calls = %d", n)
	}
	if said := a.said(apBuyer); !strings.Contains(said, firstWords(T("users.extend.thanks"), 20)) {
		t.Fatalf("customer was told %q", said)
	}
	if got := a.said(apChannel); !strings.Contains(got, firstWords(T("Admin.Report.extend"), 20)) {
		t.Fatalf("report channel was not told: %q", got)
	}
}

// The short wallet: the pending renewal is written down before Processing_value
// is overwritten with the amount, because that is what the payment is tagged from.
func TestConfirmRenewWithAShortWalletRemembersWhatIsBeingPaidFor(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	c := a.ctx("20000", "0")

	if !c.confirmRenew("c1") {
		t.Fatal("the flow must stop at the payment choice")
	}
	a.ran(t, reDebit, 0)
	if len(a.panelQ) != 0 {
		t.Fatalf("the panel was called: %v", a.panelQ)
	}
	tow := "SET `Processing_value_tow` = \\? WHERE `id` = \\? renewafterpay\\|" + apBuyer
	one := "SET `Processing_value_one` = \\? WHERE `id` = \\? " + apSvc + "\\|c1\\|" + apBuyer
	amount := "SET `Processing_value` = \\? WHERE `id` = \\? 30000\\|" + apBuyer
	a.ran(t, tow, 1)
	a.ran(t, one, 1)
	a.ran(t, amount, 1)
	if !(a.indexOf(t, tow, 0) < a.indexOf(t, amount, 0) && a.indexOf(t, one, 0) < a.indexOf(t, amount, 0)) {
		t.Fatalf("the pending renewal must be saved before Processing_value is overwritten:\n%s", strings.Join(a.f.log, "\n"))
	}
	a.ran(t, "SET step = \\? WHERE id = \\? get_step_payment\\|", 1)
}

// Two purchases racing for the same money: the balance read said enough, the
// atomic debit says no. Nothing is taken, the panel is not touched, and the
// customer is sent to pay the difference like any short wallet.
func TestConfirmRenewLosingARaceForTheBalanceDoesNotRenew(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.f.exec(`Balance = Balance - `, 0)
	c := a.ctx("70000", "0")

	if !c.confirmRenew("c1") {
		t.Fatal("the flow must stop at the payment choice")
	}
	a.ran(t, reDebit, 1)
	a.ran(t, `Balance = Balance \+`, 0)
	a.ran(t, reInvActive, 0)
	if len(a.panelQ) != 0 {
		t.Fatalf("the panel was called: %v", a.panelQ)
	}
	a.ran(t, "SET `Processing_value_tow` = \\? WHERE `id` = \\? renewafterpay\\|"+apBuyer, 1)
	// the balance read again says the wallet covers the price (a top-up landed
	// meanwhile): the whole price is asked for, never a negative amount
	a.ran(t, "SET `Processing_value` = \\? WHERE `id` = \\? 50000\\|"+apBuyer, 1)
	if said := a.said(apBuyer); strings.Contains(said, firstWords(T("users.extend.thanks"), 20)) {
		t.Fatalf("customer was told the renewal is done: %q", said)
	}
}

// The Mit panel refuses a renewal paid from the wallet: the price is added
// back to whatever the balance is now (not written back from a balance read
// earlier), and the customer and admins are told.
func TestConfirmRenewMitRefusalGivesTheMoneyBackAtomically(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.modifyReply = `{"success":false,"detail":"Insufficient traffic"}`
	c := a.ctx("70000", "0")

	if !c.confirmRenew("c1") {
		t.Fatal("a refused renewal stops the flow, as before")
	}
	a.ran(t, reDebit, 1)
	refund := a.ran(t, `Balance = Balance \+`, 1)
	if !strings.HasSuffix(refund[0], " 50000|"+apBuyer) {
		t.Fatalf("refund = %q", refund[0])
	}
	// the stale write-back that used to do this must be gone
	a.ran(t, "UPDATE `user` SET `Balance`", 0)
	a.ran(t, reInvActive, 0)
	if said := a.said(apBuyer); !strings.Contains(said, firstWords(T("users.extend.ErrorExtend"), 20)) {
		t.Fatalf("customer was told %q", said)
	}
	if got := a.said(apAdmin); !strings.Contains(got, "Insufficient traffic") || !strings.Contains(got, apSvc) {
		t.Fatalf("admin was told %q", got)
	}
}

func TestConfirmExtraVolumeFromTheWalletIsUnchanged(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("1000")
	c := a.ctx("70000", "1000")

	if c.confirmExtraVolume("5") {
		t.Fatal("a completed purchase lets the other handlers run, as before")
	}
	debit := a.ran(t, reDebit, 1)
	if !strings.HasSuffix(debit[0], " 5000|"+apBuyer+"|5000") {
		t.Fatalf("debit = %q", debit[0])
	}
	a.ran(t, `Balance = Balance \+`, 0)
	if body := a.bodies["PUT /panpan/admin/user/"+apSvc]; !strings.Contains(body, `"total":6442450944`) {
		t.Fatalf("panel was sent %s", body)
	}
	if said := a.said(apBuyer); !strings.Contains(said, T("users.Extra_volume.extraadded")) {
		t.Fatalf("customer was told %q", said)
	}
	if got := a.said(apChannel); !strings.Contains(got, firstWords(T("Admin.Report.Extra_volume"), 20)) {
		t.Fatalf("report channel was not told: %q", got)
	}
}

func TestConfirmExtraVolumeWithAShortWalletRemembersWhatIsBeingPaidFor(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("1000")
	c := a.ctx("2000", "1000")

	if !c.confirmExtraVolume("5") {
		t.Fatal("the flow must stop at the payment choice")
	}
	a.ran(t, reDebit, 0)
	if len(a.panelQ) != 0 {
		t.Fatalf("the panel was called: %v", a.panelQ)
	}
	tow := "SET `Processing_value_tow` = \\? WHERE `id` = \\? extravolafterpay\\|" + apBuyer
	one := "SET `Processing_value_one` = \\? WHERE `id` = \\? " + apSvc + "\\|5\\|" + apBuyer
	amount := "SET `Processing_value` = \\? WHERE `id` = \\? 3000\\|" + apBuyer
	a.ran(t, tow, 1)
	a.ran(t, one, 1)
	a.ran(t, amount, 1)
	if !(a.indexOf(t, tow, 0) < a.indexOf(t, amount, 0) && a.indexOf(t, one, 0) < a.indexOf(t, amount, 0)) {
		t.Fatalf("the pending purchase must be saved before Processing_value is overwritten:\n%s", strings.Join(a.f.log, "\n"))
	}
}

func TestConfirmExtraVolumeMitRefusalGivesTheMoneyBackAtomically(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("1000")
	a.modifyReply = `{"success":false,"detail":"Insufficient traffic"}`
	c := a.ctx("70000", "1000")

	if !c.confirmExtraVolume("5") {
		t.Fatal("a refused purchase stops the flow, as before")
	}
	a.ran(t, reDebit, 1)
	refund := a.ran(t, `Balance = Balance \+`, 1)
	if !strings.HasSuffix(refund[0], " 5000|"+apBuyer) {
		t.Fatalf("refund = %q", refund[0])
	}
	a.ran(t, "UPDATE `user` SET `Balance`", 0)
	if said := a.said(apBuyer); !strings.Contains(said, firstWords(T("users.Extra_volume.ErrorExtra"), 20)) {
		t.Fatalf("customer was told %q", said)
	}
	if got := a.said(apAdmin); !strings.Contains(got, "Insufficient traffic") {
		t.Fatalf("admin was told %q", got)
	}
}

func TestConfirmExtraVolumeFromTheWalletLeavesAServiceItCannotReadOrCap(t *testing.T) {
	for _, tc := range extraVolumeUnsafeServices {
		t.Run(tc.name, func(t *testing.T) {
			a := newAfterPay(t)
			a.settingRow("1000")
			a.userReply = tc.userReply
			c := a.ctx("70000", "1000")

			if !c.confirmExtraVolume("5") {
				t.Fatal("a refused purchase stops the flow")
			}
			a.ran(t, reDebit, 0)
			a.ran(t, `Balance = Balance \+`, 0)
			if w := a.panelWrites(); len(w) != 0 {
				t.Fatalf("the panel was changed: %v", w)
			}
			if said := a.said(apBuyer); !strings.Contains(said, firstWords(T("users.Extra_volume.ErrorExtra"), 20)) {
				t.Fatalf("customer was told %q", said)
			}
			if strings.Contains(a.said(apBuyer), T("users.Extra_volume.extraadded")) {
				t.Fatal("customer was told the volume was added")
			}
			if got := a.said(apAdmin); got == "" {
				t.Fatal("admins were not told")
			}
			if got := a.said(apChannel); got != "" {
				t.Fatalf("a failed purchase was reported as a sale: %q", got)
			}
		})
	}
}

// With no price per GB nothing is debited and nothing is refunded.
func TestConfirmExtraVolumeWithNoRateTakesNothing(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.modifyReply = `{"success":false,"detail":"Insufficient traffic"}`
	c := a.ctx("0", "0")
	if !c.confirmExtraVolume("5") {
		t.Fatal("a refused purchase stops the flow")
	}
	a.ran(t, reDebit, 0)
	a.ran(t, `Balance = Balance \+`, 0)
}

// ---------------------------------------------------------------------------
// Every place that records a receipt writes the same tag

// The SMS-app approval used to copy the purchase tag by hand, without checking
// that it named anything. It builds the tag the way the other entry points do.
func TestApproveAutopayOrderTagsARenewalReceipt(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.f.query([]string{"id", "id_user", "id_order", "status", "amount"}, `FROM .?autopay_order`,
		[]driver.Value{"9", apBuyer, "", "open", "30000"})
	a.f.answers = append([]*fakeAnswer{{
		re:   regexp.MustCompile(`FROM .?user`),
		cols: []string{"id", "username", "Balance", "Processing_value_tow", "Processing_value_one"},
		rows: [][]driver.Value{{apBuyer, "mmd", "20000", stateRenew, apSvc + "|c1"}},
	}}, a.f.answers...)

	a.b.approveAutopayOrder("9")

	ins := a.ran(t, `INSERT INTO Payment_report`, 1)
	if !strings.HasSuffix(ins[0], "|renew|"+apSvc+"|c1") {
		t.Fatalf("receipt was written as %q", ins[0])
	}
}

func TestApproveAutopayOrderDoesNotTagWhatItCannotHonour(t *testing.T) {
	a := newAfterPay(t)
	a.settingRow("0")
	a.f.query([]string{"id", "id_user", "id_order", "status", "amount"}, `FROM .?autopay_order`,
		[]driver.Value{"9", apBuyer, "", "open", "30000"})
	// the state names a purchase, but there is no unpaid invoice of that name
	a.f.answers = append([]*fakeAnswer{{
		re:   regexp.MustCompile(`FROM .?user`),
		cols: []string{"id", "username", "Balance", "Processing_value_tow", "Processing_value_one"},
		rows: [][]driver.Value{{apBuyer, "mmd", "20000", "getconfigafterpay", "ghost"}},
	}}, a.f.answers...)
	a.noRow(`FROM .?invoice.? WHERE .?username`)

	a.b.approveAutopayOrder("9")

	ins := a.ran(t, `INSERT INTO Payment_report`, 1)
	if !strings.HasSuffix(ins[0], "|0|0") {
		t.Fatalf("receipt was written as %q", ins[0])
	}
}
