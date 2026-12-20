package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

type telegramUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
		From struct {
			ID int64 `json:"id"`
		} `json:"from"`
	} `json:"message"`
}

type telegramUpdatesResponse struct {
	OK          bool             `json:"ok"`
	Description string           `json:"description"`
	Result      []telegramUpdate `json:"result"`
}

type telegramAPIResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
}

var telegramHTTP = &http.Client{Timeout: 45 * time.Second}
var telegramReady atomic.Bool
var veiledRateMu sync.Mutex
var veiledLastRequest = make(map[int64]time.Time)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:   "bot",
		Short: "Run the public Telegram bot",
		RunE:  runTelegramBot,
	})
}

func runTelegramBot(cmd *cobra.Command, args []string) error {
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if token == "" {
		return errors.New("TELEGRAM_BOT_TOKEN is required")
	}

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !telegramReady.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"status":"unhealthy","service":"phoneinfoga-telegram"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","service":"phoneinfoga-telegram"}`)
	})
	go func() {
		if err := http.ListenAndServe(":"+port, mux); err != nil {
			logrus.WithError(err).Error("Health server stopped")
		}
	}()

	// This bot uses long polling. Remove an old webhook while preserving queued updates.
	if err := deleteTelegramWebhook(token); err != nil {
		telegramReady.Store(false)
		return err
	}

	logrus.Info("Telegram bot started; health endpoint is available at /health")
	return pollTelegram(context.Background(), token)
}

func deleteTelegramWebhook(token string) error {
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/deleteWebhook?drop_pending_updates=false", token)
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return errors.New("could not prepare Telegram webhook cleanup request")
	}
	resp, err := telegramHTTP.Do(req)
	if err != nil {
		return errors.New("Telegram webhook cleanup request failed; check network connectivity and bot token")
	}
	defer resp.Body.Close()
	var result telegramAPIResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result); err != nil {
		return fmt.Errorf("Telegram webhook cleanup returned HTTP %s with an unreadable response", resp.Status)
	}
	if resp.StatusCode != http.StatusOK || !result.OK {
		detail := strings.ReplaceAll(result.Description, token, "[REDACTED]")
		return fmt.Errorf("Telegram webhook cleanup failed (HTTP %s): %s", resp.Status, detail)
	}
	return nil
}

func telegramOffsetPath() string {
	if path := strings.TrimSpace(os.Getenv("TELEGRAM_OFFSET_FILE")); path != "" {
		return path
	}
	return "/var/data/telegram-offset"
}

func loadTelegramOffset() (int64, error) {
	data, err := os.ReadFile(telegramOffsetPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	offset, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || offset < 0 {
		return 0, errors.New("stored Telegram polling offset is invalid")
	}
	return offset, nil
}

func saveTelegramOffset(offset int64) error {
	path := telegramOffsetPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(offset, 10)), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func pollTelegram(ctx context.Context, token string) error {
	offset, err := loadTelegramOffset()
	if err != nil {
		return fmt.Errorf("could not load Telegram polling offset: %w", err)
	}
	for {
		updates, err := getTelegramUpdates(ctx, token, offset)
		if err != nil {
			telegramReady.Store(false)
			logrus.WithError(err).Warn("Telegram polling failed; retrying")
			time.Sleep(3 * time.Second)
			continue
		}
		telegramReady.Store(true)
		for _, update := range updates {
			if update.Message != nil && update.Message.Chat.Type == "private" {
				if err := handleTelegramMessage(token, update.Message.Chat.ID, update.Message.From.ID, update.Message.Text); err != nil {
					logrus.WithError(err).Warn("Telegram update could not be completed; it will be retried")
					telegramReady.Store(false)
					time.Sleep(3 * time.Second)
					break
				}
			}
			// Only acknowledge an update after it was handled (or intentionally ignored).
			nextOffset := update.UpdateID + 1
			if err := saveTelegramOffset(nextOffset); err != nil {
				logrus.WithError(err).Error("Could not persist Telegram polling offset")
				telegramReady.Store(false)
				time.Sleep(3 * time.Second)
				break
			}
			offset = nextOffset
		}
	}
}

func getTelegramUpdates(ctx context.Context, token string, offset int64) ([]telegramUpdate, error) {
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?timeout=30&offset=%d", token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("could not prepare Telegram polling request")
	}
	resp, err := telegramHTTP.Do(req)
	if err != nil {
		// Do not return the raw transport error: it can contain the token-bearing URL.
		return nil, errors.New("Telegram getUpdates request failed (network or TLS error)")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		safeBody := strings.ReplaceAll(strings.TrimSpace(string(body)), token, "[REDACTED]")
		return nil, fmt.Errorf("Telegram returned HTTP %s: %s", resp.Status, safeBody)
	}
	var result telegramUpdatesResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, errors.New("Telegram returned an invalid getUpdates response")
	}
	if !result.OK {
		detail := strings.ReplaceAll(result.Description, token, "[REDACTED]")
		return nil, fmt.Errorf("Telegram API rejected getUpdates: %s", detail)
	}
	return result.Result, nil
}

func sendTelegramMessage(token string, chatID int64, message string) error {
	payload, err := json.Marshal(map[string]interface{}{"chat_id": chatID, "text": message})
	if err != nil {
		return errors.New("could not encode Telegram reply")
	}
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return errors.New("could not prepare Telegram reply")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := telegramHTTP.Do(req)
	if err != nil {
		return errors.New("Telegram sendMessage request failed (network or TLS error)")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		safeBody := strings.ReplaceAll(strings.TrimSpace(string(body)), token, "[REDACTED]")
		return fmt.Errorf("Telegram sendMessage returned HTTP %s: %s", resp.Status, safeBody)
	}
	return nil
}

func telegramCommand(text string) (string, []string) {
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) == 0 {
		return "", nil
	}
	name := strings.SplitN(parts[0], "@", 2)[0]
	return name, parts[1:]
}

func handleTelegramMessage(token string, chatID, userID int64, text string) error {
	command, args := telegramCommand(text)
	switch command {
	case "/start", "/help":
		return sendTelegramMessage(token, chatID,
			"مرحباً بك في PhoneInfoga Bot\n\n"+
				"الأوامر المتاحة:\n/start - بدء الاستخدام\n/help - المساعدة\n"+
				"/scan +14155552671 - فحص PhoneInfoga\n"+
				"/veiled +967771296378 - بيانات الرقم التقنية العامة عبر Veiled Eye\n"+
				"/domain example.com - تحليل DNS وشهادة TLS للدومين\n\n"+
				"أو أرسل رقم الهاتف مباشرة مثل +967771296378 ليبدأ التحليل التلقائي بجميع الأدوات.\\n"+
				"النتائج متاحة في المحادثات الخاصة فقط. استخدم الخدمة للأرقام التي تملك حق فحصها.")
	case "/veiled":
		if len(args) != 1 {
			return sendTelegramMessage(token, chatID, "طريقة الاستخدام:\n/veiled +967771296378")
		}
		number := args[0]
		if !validInternationalPhone(number) {
			return sendTelegramMessage(token, chatID, "❌ أدخل الرقم بالصيغة الدولية، مثال: +967771296378")
		}
		if !allowVeiledRequest(userID) {
			return sendTelegramMessage(token, chatID, "⏳ انتظر 20 ثانية قبل طلب فحص Veiled Eye آخر.")
		}
		if err := sendTelegramMessage(token, chatID, "⏳ جارٍ تحليل البيانات التقنية العامة عبر Veiled Eye..."); err != nil {
			return err
		}
		output, err := runVeiledEyeScan(number)
		if err != nil {
			logrus.WithError(err).Warn("Veiled Eye scan failed")
			return sendTelegramMessage(token, chatID, "تعذر تشغيل Veiled Eye. تحقق من سجل Render أو أعد المحاولة لاحقاً.")
		}
		return sendTelegramMessage(token, chatID, output)
	case "/domain":
		if len(args) != 1 {
			return sendTelegramMessage(token, chatID, "طريقة الاستخدام:\\n/domain example.com")
		}
		if err := sendTelegramMessage(token, chatID, "⏳ جارٍ جمع سجلات DNS وفحص شهادة TLS العامة..."); err != nil {
			return err
		}
		output, err := runDomainRecon(args[0])
		if err != nil {
			return sendTelegramMessage(token, chatID, "❌ تعذر تحليل النطاق: "+err.Error())
		}
		return sendTelegramMessage(token, chatID, output)
	case "/scan":
		if len(args) != 1 {
			return sendTelegramMessage(token, chatID, "طريقة الاستخدام:\n/scan +14155552671")
		}
		number := args[0]
		if !validInternationalPhone(number) {
			return sendTelegramMessage(token, chatID, "❌ أدخل الرقم بالصيغة الدولية، مثال: +14155552671")
		}
		if err := sendTelegramMessage(token, chatID, "⏳ جارٍ تحليل المعلومات العامة للرقم: "+number); err != nil {
			return err
		}
		output, err := runPhoneInfogaScan(number)
		if err != nil {
			logrus.WithError(err).Warn("PhoneInfoga scan failed")
			return sendTelegramMessage(token, chatID, "تعذر إكمال الفحص. تحقق من صيغة الرقم وإعدادات الخدمة.")
		}
		if len(output) > 3500 {
			output = output[:3500] + "\n… تم اختصار النتيجة."
		}
		if strings.TrimSpace(output) == "" {
			output = "لم يُرجع محرك الفحص نتائج نصية لهذا الرقم."
		}
		return sendTelegramMessage(token, chatID, "📋 نتيجة الفحص\n\n"+output)
	default:
		// A bare international number is treated as an automatic scan request.
		// Keep command handling explicit, but remove the need for /scan or /veiled.
		if validInternationalPhone(strings.TrimSpace(text)) {
			return runAutomaticPhoneScan(token, chatID, userID, strings.TrimSpace(text))
		}
		return sendTelegramMessage(token, chatID,
			"أرسل رقم الهاتف مباشرة بالصيغة الدولية، مثال: +967771296378\\n"+
				"سأشغّل أدوات التحليل المتاحة تلقائياً دون الحاجة إلى كتابة أي أمر.")
	}
}

func runAutomaticPhoneScan(token string, chatID, userID int64, number string) error {
	if !allowVeiledRequest(userID) {
		return sendTelegramMessage(token, chatID, "⏳ انتظر 20 ثانية قبل طلب تحليل رقم آخر.")
	}
	if err := sendTelegramMessage(token, chatID,
		"🔎 بدأ التحليل التلقائي للرقم: "+number+"\\n"+
			"سيتم تشغيل PhoneInfoga وVeiled Eye وجمع البيانات التقنية العامة المتاحة..."); err != nil {
		return err
	}

	var sections []string
	phoneOutput, phoneErr := runPhoneInfogaScan(number)
	if phoneErr != nil {
		logrus.WithError(phoneErr).Warn("Automatic PhoneInfoga scan failed")
		sections = append(sections, "📡 PhoneInfoga\\nتعذر إكمال هذا الجزء من الفحص.")
	} else {
		phoneOutput = strings.TrimSpace(phoneOutput)
		if phoneOutput == "" {
			phoneOutput = "لم يُرجع المحرك نتائج نصية."
		}
		if len(phoneOutput) > 2200 {
			phoneOutput = phoneOutput[:2200] + "\\n… تم اختصار النتيجة."
		}
		sections = append(sections, "📡 PhoneInfoga\\n"+phoneOutput)
	}

	veiledOutput, veiledErr := runVeiledEyeScan(number)
	if veiledErr != nil {
		logrus.WithError(veiledErr).Warn("Automatic Veiled Eye scan failed")
		sections = append(sections, "🧭 Veiled Eye\\nتعذر إكمال هذا الجزء من الفحص.")
	} else {
		sections = append(sections, veiledOutput)
	}

	report := "📋 التقرير الموحّد\\nالرقم: "+number+"\\n\\n"+
		strings.Join(sections, "\\n\\n--------------------\\n\\n")+
		"\\n\\nملاحظة: النتائج بيانات تقنية عامة فقط، وقد تختلف حسب توفر بيانات شركات الاتصالات. لا تتضمن تحديد هوية صاحب الرقم أو حساباته الخاصة."
	if len(report) > 3900 {
		report = report[:3900] + "\\n… تم اختصار التقرير."
	}
	return sendTelegramMessage(token, chatID, report)
}

func validInternationalPhone(number string) bool {
	if len(number) < 8 || len(number) > 16 || !strings.HasPrefix(number, "+") {
		return false
	}
	for _, digit := range number[1:] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

func allowVeiledRequest(userID int64) bool {
	veiledRateMu.Lock()
	defer veiledRateMu.Unlock()
	now := time.Now()
	if last, ok := veiledLastRequest[userID]; ok && now.Sub(last) < 20*time.Second {
		return false
	}
	veiledLastRequest[userID] = now
	return true
}

func runVeiledEyeScan(number string) (string, error) {
	if !validInternationalPhone(number) {
		return "", errors.New("invalid international phone number")
	}
	workDir, err := os.MkdirTemp("", "veiled-eye-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)

	outputPath := filepath.Join(workDir, "report.json")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// The CLI receives the validated number as one argument; no shell is invoked.
	cmd := exec.CommandContext(ctx, "veiled-eye", "scan",
		"--modules", "phone", "--no-chain", "--no-crossref",
		"--output", outputPath, number)
	cmd.Dir = workDir
	env := os.Environ()
	for _, key := range []string{"TELEGRAM_BOT_TOKEN", "VEILED_HOME", "VEILED_PHONE_IGNORANT", "VEILED_PHONE_WEB", "VEILED_PHONE_REGION", "VEILED_QUIET"} {
		prefix := key + "="
		filtered := env[:0]
		for _, item := range env {
			if !strings.HasPrefix(item, prefix) {
				filtered = append(filtered, item)
			}
		}
		env = filtered
	}
	cmd.Env = append(env,
		"VEILED_HOME="+workDir,
		"VEILED_PHONE_IGNORANT=0",
		"VEILED_PHONE_WEB=0",
		"VEILED_PHONE_REGION=YE",
		"VEILED_QUIET=1",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("Veiled Eye scan timed out")
		}
		return "", fmt.Errorf("Veiled Eye command failed: %w: %s", err, strings.TrimSpace(string(output)))
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		return "", err
	}
	var report map[string]map[string][]map[string]interface{}
	if err := json.Unmarshal(data, &report); err != nil {
		return "", err
	}
	moduleResults := report["phone"]
	records := moduleResults[number]
	if len(records) < 4 {
		return "", errors.New("Veiled Eye returned an incomplete report")
	}
	raw, ok := records[3]["raw"].(map[string]interface{})
	if !ok {
		return "", errors.New("Veiled Eye did not return phone metadata")
	}
	numbers, ok := raw["numbers"].([]interface{})
	if !ok || len(numbers) == 0 {
		return "", errors.New("Veiled Eye returned no phone data")
	}
	info, ok := numbers[0].(map[string]interface{})
	if !ok {
		return "", errors.New("Veiled Eye returned an invalid phone record")
	}

	get := func(key string) string {
		if value, ok := info[key].(string); ok && value != "" {
			return value
		}
		return "غير متاح"
	}
	valid := "غير صالح أو غير معروف"
	if value, ok := info["valid"].(bool); ok && value {
		valid = "صالح"
	}
	timezones := "غير متاح"
	if values, ok := info["timezones"].([]interface{}); ok && len(values) > 0 {
		items := make([]string, 0, len(values))
		for _, value := range values {
			if s, ok := value.(string); ok {
				items = append(items, s)
			}
		}
		if len(items) > 0 {
			timezones = strings.Join(items, ", ")
		}
	}
	return "🔎 نتيجة Veiled Eye\n\n" +
		"الرقم: " + get("international") + "\n" +
		"الحالة: " + valid + "\n" +
		"الدولة: " + get("country") + "\n" +
		"المنطقة: " + get("region") + "\n" +
		"شركة الاتصالات: " + get("carrier") + "\n" +
		"نوع الخط: " + get("line_type") + "\n" +
		"المناطق الزمنية: " + timezones + "\n\n" +
		"ملاحظة: تم تعطيل فحوص الحسابات والبحث عبر الويب؛ النتيجة تقتصر على بيانات الرقم التقنية العامة.", nil
}

// runDomainRecon performs passive DNS lookups and a TLS handshake against a public hostname.
func runDomainRecon(input string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(input))
	host = strings.TrimSuffix(host, ".")
	if len(host) == 0 || len(host) > 253 || strings.ContainsAny(host, "/\\\\:@?# ") {
		return "", errors.New("أدخل اسم نطاق صحيحاً مثل example.com")
	}
	if net.ParseIP(host) != nil {
		return "", errors.New("أدخل اسم نطاق وليس عنوان IP")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("صيغة اسم النطاق غير صحيحة")
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", errors.New("اسم النطاق يجب أن يستخدم أحرف ASCII قياسية")
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return "", errors.New("لم يتم العثور على سجلات A/AAAA عامة")
	}
	for _, item := range ips {
		ip := item.IP
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return "", errors.New("تم رفض النطاق لأنه يحل إلى عنوان غير عام")
		}
	}
	ipStrings := make([]string, 0, len(ips))
	for _, item := range ips { ipStrings = append(ipStrings, item.IP.String()) }
	var lines []string
	lines = append(lines, "🌐 تقرير النطاق: "+host, "", "📍 عناوين IP:", strings.Join(ipStrings, ", "))
	if records, e := net.DefaultResolver.LookupMX(ctx, host); e == nil && len(records) > 0 {
		values := make([]string, 0, len(records))
		for _, record := range records { values = append(values, strings.TrimSuffix(record.Host, ".")+" (أولوية "+strconv.Itoa(int(record.Pref))+")") }
		lines = append(lines, "", "✉️ سجلات MX:", strings.Join(values, "\n"))
	} else { lines = append(lines, "", "✉️ سجلات MX: غير متاحة") }
	if records, e := net.DefaultResolver.LookupNS(ctx, host); e == nil && len(records) > 0 {
		values := make([]string, 0, len(records))
		for _, record := range records { values = append(values, strings.TrimSuffix(record.Host, ".")) }
		lines = append(lines, "", "🧭 خوادم DNS:", strings.Join(values, ", "))
	}
	if records, e := net.DefaultResolver.LookupTXT(ctx, host); e == nil && len(records) > 0 {
		if len(records) > 5 { records = records[:5] }
		lines = append(lines, "", "📝 سجلات TXT:", strings.Join(records, "\n"))
	}
	// Pin the TLS connection to an already-validated public IP to avoid DNS rebinding.
	conn, dialErr := net.DialTimeout("tcp", net.JoinHostPort(ips[0].IP.String(), "443"), 5*time.Second)
	if dialErr == nil {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		_ = tlsConn.SetDeadline(time.Now().Add(5*time.Second))
		if handshakeErr := tlsConn.Handshake(); handshakeErr == nil {
			state := tlsConn.ConnectionState()
			if len(state.PeerCertificates) > 0 {
				cert := state.PeerCertificates[0]
				lines = append(lines, "", "🔐 شهادة TLS:", "المُصدر: "+cert.Issuer.String(), "صالحة من: "+cert.NotBefore.UTC().Format("2006-01-02"), "تنتهي: "+cert.NotAfter.UTC().Format("2006-01-02"), "بروتوكول: "+fmt.Sprintf("0x%04x", state.Version))
			}
		} else { lines = append(lines, "", "🔐 شهادة TLS: تعذر إكمال المصافحة") }
		_ = tlsConn.Close()
	} else { lines = append(lines, "", "🔐 شهادة TLS: المنفذ 443 غير متاح") }
	lines = append(lines, "", "ملاحظة: فحص سلبي لسجلات DNS وشهادة TLS العامة فقط؛ لا يجري استغلالاً أو فحص منافذ.")
	report := strings.Join(lines, "\n")
	if len(report) > 3800 { report = report[:3800] + "\n… تم اختصار التقرير." }
	return report, nil
}

func runPhoneInfogaScan(number string) (string, error) {
	if !validInternationalPhone(number) {
		return "", errors.New("invalid international phone number")
	}
	// os.Executable resolves to this application's own trusted binary. The
	// untrusted phone number is a separate argv value, never shell input.
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "scan", "--number", number)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("PhoneInfoga scan timed out")
		}
		return "", fmt.Errorf("PhoneInfoga scan failed: %w", err)
	}
	result := strings.TrimSpace(stdout.String())
	if result == "" {
		result = strings.TrimSpace(stderr.String())
	}
	return result, nil
}
