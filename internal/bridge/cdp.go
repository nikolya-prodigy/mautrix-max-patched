package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/id"
)

type cdpLoginSession struct {
	mu                 sync.Mutex
	cancel             context.CancelFunc
	browserCtx         context.Context
	smsCode            string
	twoFAPassword      string
	firstName          string
	lastName           string
	pendingAvatarChan  chan string
	isWaitingForAvatar bool
	tempFiles          []string
}

func (s *cdpLoginSession) addTempFile(path string) {
	s.mu.Lock()
	s.tempFiles = append(s.tempFiles, path)
	s.mu.Unlock()
}

func (s *cdpLoginSession) cleanupTempFiles() {
	s.mu.Lock()
	files := append([]string(nil), s.tempFiles...)
	s.tempFiles = nil
	s.mu.Unlock()
	for _, f := range files {
		_ = os.Remove(f)
	}
}

func (s *cdpLoginSession) takeScreenshotAndSend(ctx context.Context, roomID id.RoomID, label string, caption string) {
	s.mu.Lock()
	bCtx := s.browserCtx
	s.mu.Unlock()

	snapCtx := ctx
	if bCtx != nil {
		ssCtx, ssCancel := context.WithTimeout(bCtx, 45*time.Second)
		defer ssCancel()
		snapCtx = ssCtx
	}
	var buf []byte
	if err := chromedp.Run(snapCtx, chromedp.CaptureScreenshot(&buf)); err == nil && len(buf) > 0 {
		log.Printf("[Go Chromedp Screenshot] Captured %s (%d bytes)", label, len(buf))
		if roomID != "" {
			sendEncryptedImage(snapCtx, roomID, buf, caption)
		}
	} else {
		log.Printf("[Go Chromedp Error] Failed to take screenshot %s: %v (buf size: %d)", label, err, len(buf))
	}
}

var (
	cdpSessionsMu sync.Mutex
	cdpSessions   = make(map[id.UserID]*cdpLoginSession)
)

func getCDPSession(mxid id.UserID) *cdpLoginSession {
	cdpSessionsMu.Lock()
	defer cdpSessionsMu.Unlock()
	return cdpSessions[mxid]
}

func startCDPSession(mxid id.UserID, cancel context.CancelFunc) *cdpLoginSession {
	cdpSessionsMu.Lock()
	defer cdpSessionsMu.Unlock()
	if prev, ok := cdpSessions[mxid]; ok && prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	sess := &cdpLoginSession{cancel: cancel}
	cdpSessions[mxid] = sess
	return sess
}

func finishCDPSession(mxid id.UserID, sess *cdpLoginSession) {
	cdpSessionsMu.Lock()
	if cur, ok := cdpSessions[mxid]; ok && cur == sess {
		delete(cdpSessions, mxid)
	}
	cdpSessionsMu.Unlock()
	if sess != nil {
		sess.mu.Lock()
		sess.cancel = nil
		sess.browserCtx = nil
		sess.smsCode = ""
		sess.twoFAPassword = ""
		sess.firstName = ""
		sess.lastName = ""
		sess.isWaitingForAvatar = false
		sess.pendingAvatarChan = nil
		sess.mu.Unlock()
		sess.cleanupTempFiles()
	}
}

func IsWaitingForRegistrationAvatar(mxid id.UserID) bool {
	sess := getCDPSession(mxid)
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.isWaitingForAvatar
}

func SetPendingRegistrationAvatar(mxid id.UserID, filePath string) bool {
	sess := getCDPSession(mxid)
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if !sess.isWaitingForAvatar || sess.pendingAvatarChan == nil {
		return false
	}
	select {
	case sess.pendingAvatarChan <- filePath:
		sess.tempFiles = append(sess.tempFiles, filePath)
		return true
	default:
		return false
	}
}

func SkipPendingRegistrationAvatar(mxid id.UserID) bool {
	sess := getCDPSession(mxid)
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if !sess.isWaitingForAvatar || sess.pendingAvatarChan == nil {
		return false
	}
	select {
	case sess.pendingAvatarChan <- "SKIP":
		return true
	default:
		return false
	}
}

func HandleRegistrationAvatarMessage(ctx context.Context, mxid id.UserID, mediaURI id.ContentURIString, enc *attachment.EncryptedFile) bool {
	if mediaURI == "" {
		return false
	}
	mxcParsed, err := id.ParseContentURI(string(mediaURI))
	if err != nil {
		log.Printf("[Registration Avatar ERROR] ParseContentURI failed: %v", err)
		return false
	}
	imgData, err := as.BotIntent().DownloadBytes(ctx, mxcParsed)
	if err != nil {
		log.Printf("[Registration Avatar ERROR] DownloadBytes failed: %v", err)
		return false
	}
	if enc != nil {
		decryptedBytes, err := enc.Decrypt(imgData)
		if err != nil || len(decryptedBytes) == 0 {
			log.Printf("[Registration Avatar ERROR] Encrypted file decrypt failed: %v", err)
			return false
		}
		imgData = decryptedBytes
	}

	jpegBytes, err := convertToJPEG(imgData)
	if err != nil {
		log.Printf("[Registration Avatar ERROR] convertToJPEG failed: %v", err)
		jpegBytes = imgData
	}

	tmpFile, err := os.CreateTemp("", "mautrix-max-reg-avatar-*.jpg")
	if err != nil {
		log.Printf("[Registration Avatar ERROR] CreateTemp failed: %v", err)
		return false
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(jpegBytes); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		log.Printf("[Registration Avatar ERROR] Write failed: %v", err)
		return false
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		log.Printf("[Registration Avatar ERROR] Close failed: %v", err)
		return false
	}

	if !SetPendingRegistrationAvatar(mxid, tmpPath) {
		_ = os.Remove(tmpPath)
		return false
	}
	return true
}

func SetPendingSMSCode(mxid id.UserID, code string) bool {
	sess := getCDPSession(mxid)
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	sess.smsCode = strings.TrimSpace(code)
	sess.mu.Unlock()
	return true
}

func SetPending2FAPassword(mxid id.UserID, pwd string) bool {
	sess := getCDPSession(mxid)
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	sess.twoFAPassword = strings.TrimSpace(pwd)
	sess.mu.Unlock()
	return true
}

func SetPendingRegistrationName(mxid id.UserID, nameArg string) bool {
	sess := getCDPSession(mxid)
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	parts := strings.Fields(nameArg)
	if len(parts) > 0 {
		sess.firstName = parts[0]
		if len(parts) > 1 {
			sess.lastName = strings.Join(parts[1:], " ")
		} else {
			sess.lastName = ""
		}
	}
	first := sess.firstName
	last := sess.lastName
	sess.mu.Unlock()
	log.Printf("[Go Chromedp] Pending registration name set for %s: first=%q last=%q", mxid, first, last)
	return true
}

func CancelLogin(mxid id.UserID) bool {
	cdpSessionsMu.Lock()
	sess, ok := cdpSessions[mxid]
	if ok && sess != nil {
		delete(cdpSessions, mxid)
	}
	cdpSessionsMu.Unlock()
	if ok && sess != nil {
		sess.mu.Lock()
		cancel := sess.cancel
		sess.cancel = nil
		sess.mu.Unlock()
		if cancel != nil {
			cancel()
			return true
		}
	}
	return false
}

func RunChromedpRegister(parentCtx context.Context, u *User, rawPhone string) {
	RunChromedpAuth(parentCtx, u, rawPhone, true)
}

func RunChromedpLogin(parentCtx context.Context, u *User, rawPhone string) {
	RunChromedpAuth(parentCtx, u, rawPhone, false)
}

func RunChromedpAuth(parentCtx context.Context, u *User, rawPhone string, isRegistration bool) {
	var mxid id.UserID
	if u != nil {
		mxid = u.MXID
	}
	// Use context.Background so the flow outlives the incoming HTTP transaction.
	ctxTask, cancelTask := context.WithCancel(context.Background())
	sess := startCDPSession(mxid, cancelTask)
	defer func() {
		cancelTask()
		finishCDPSession(mxid, sess)
		log.Printf("[Go Chromedp] Auth session and temporary files cleaned up for %s.", mxid)
	}()

	phone := strings.TrimPrefix(rawPhone, "+")
	if (strings.HasPrefix(phone, "7") || strings.HasPrefix(phone, "8")) && len(phone) == 11 {
		phone = phone[1:]
	}

	if isRegistration {
		log.Printf("[Go Chromedp] Starting native Go web registration for user %s", mxid)
	} else {
		log.Printf("[Go Chromedp] Starting native Go web login for user %s", mxid)
	}

	var ctrlRoom id.RoomID
	if u != nil && u.ControlRoomID != "" {
		ctrlRoom = u.ControlRoomID
	}
	if ctrlRoom != "" {
		if isRegistration {
			sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("[1/5] Запуск браузерной регистрации для %s...", rawPhone))
		} else {
			sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("[1/4] Запуск браузерной авторизации для %s...", rawPhone))
		}
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.Flag("headless", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("lang", "ru-RU,ru"),
		chromedp.Flag("window-size", "1280,800"),
		chromedp.Flag("user-agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/138.0.0.0 Safari/537.36"),
	)

	for _, execPath := range []string{"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome"} {
		if _, err := os.Stat(execPath); err == nil {
			opts = append(opts, chromedp.ExecPath(execPath))
			break
		}
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctxTask, opts...)
	defer cancelAlloc()

	cdpCtx, cancelCDP := chromedp.NewContext(allocCtx)
	defer cancelCDP()

	// Store browserCtx on the session for on-demand screenshots.
	sess.mu.Lock()
	sess.browserCtx = cdpCtx
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		sess.browserCtx = nil
		sess.mu.Unlock()
	}()

	ctx, cancelTimeout := context.WithTimeout(cdpCtx, 300*time.Second)
	defer cancelTimeout()

	var (
		networkMu  sync.Mutex
		activeReqs int
	)
	chromedp.ListenTarget(ctx, func(ev interface{}) {
		switch ev.(type) {
		case *network.EventRequestWillBeSent:
			networkMu.Lock()
			activeReqs++
			networkMu.Unlock()
		case *network.EventLoadingFinished, *network.EventLoadingFailed:
			networkMu.Lock()
			activeReqs--
			networkMu.Unlock()
		}
	})

	// Open web.max.ru with forced ru-RU navigator locale.
	log.Printf("[Go Chromedp] Navigating to https://web.max.ru...")
	if err := chromedp.Run(ctx,
		chromedp.ActionFunc(func(c context.Context) error {
			_ = network.SetExtraHTTPHeaders(network.Headers{"Accept-Language": "ru-RU,ru"}).Do(c)
			_ = emulation.SetUserAgentOverride("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36").WithAcceptLanguage("ru-RU,ru").Do(c)
			_, _ = page.AddScriptToEvaluateOnNewDocument(`
				Object.defineProperty(navigator, 'language', { get: () => 'ru-RU' });
				Object.defineProperty(navigator, 'languages', { get: () => ['ru-RU', 'ru'] });
			`).Do(c)
			return nil
		}),
	); err != nil {
		log.Printf("[Go Chromedp Warning] Setup error: %v", err)
	}

	navCtx, cancelNav := context.WithTimeout(ctx, 15*time.Second)
	defer cancelNav()
	if err := chromedp.Run(navCtx, chromedp.Navigate("https://web.max.ru")); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		log.Printf("[Go Chromedp Error] Navigation failed: %v", err)
		if ctrlRoom != "" {
			sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("Ошибка перехода на web.max.ru: %v", err))
		}
		return
	}

	firstScreenshotTaken := false

	// Wait for the phone login button to hydrate and click it.
	log.Printf("[Go Chromedp] Waiting for phone login button to render...")

	phoneBtnFound := false
	for attempt := 0; attempt < 60; attempt++ {
		// Skip clicking if the phone input is already visible.
		var nodes []*cdp.Node
		nodeCtx, cancelNode := context.WithTimeout(ctx, 2*time.Second)
		errNode := chromedp.Run(nodeCtx, chromedp.Nodes(`input[name="login"], input[type="text"], input[type="tel"]`, &nodes, chromedp.ByQueryAll))
		cancelNode()

		if errNode == nil && len(nodes) > 0 {
			if !firstScreenshotTaken {
				sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step1_auth_page.png", "Скриншот [1/4]: Открытие страницы авторизации")
				firstScreenshotTaken = true
			}
			log.Printf("[Go Chromedp SUCCESS] Input field already visible, skipping/finished button click.")
			phoneBtnFound = true
			break
		}

		var phoneClickRes string
		evalCtx, cancelEval := context.WithTimeout(ctx, 2*time.Second)
		errEval := chromedp.Run(evalCtx, chromedp.Evaluate(`(function() {
			let elements = Array.from(document.querySelectorAll('button, a, [role="button"], .button'));
			let phoneBtn = elements.find(el => {
				let t = (el.textContent || "").trim().toLowerCase();
				return (t.includes('номер') || t.includes('phone') || t.includes('по телефону')) && el.children.length < 3;
			});
			if (!phoneBtn) return "NO_PHONE_BTN";
			
			let rect = phoneBtn.getBoundingClientRect();
			if (rect.width === 0 || rect.height === 0) return "NO_PHONE_BTN";
			let style = window.getComputedStyle(phoneBtn);
			if (parseFloat(style.opacity) < 0.9 || style.visibility === 'hidden' || style.display === 'none') return "NO_PHONE_BTN";

			let topEl = document.elementFromPoint(rect.left + rect.width/2, rect.top + rect.height/2);
			if (topEl && topEl !== phoneBtn && !phoneBtn.contains(topEl)) return "COVERED";

			let spinners = document.querySelectorAll('[class*="Spinner"], [class*="loader" i], [class*="spinner" i], [role="progressbar"]');
			for (let s of spinners) {
				let sStyle = window.getComputedStyle(s);
				if (sStyle.display !== 'none' && sStyle.visibility !== 'hidden' && parseFloat(sStyle.opacity) > 0) return "LOADER";
			}
			
			return "READY";
		})()`, &phoneClickRes))
		cancelEval()

		if errEval == nil && phoneClickRes == "READY" {
			if !firstScreenshotTaken {
				sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step1_auth_page.png", "Скриншот [1/4]: Открытие страницы авторизации")
				firstScreenshotTaken = true
			}

			var clickRes string
			_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
				let elements = Array.from(document.querySelectorAll('button, a, [role="button"], .button'));
				let phoneBtn = elements.find(el => {
					let t = (el.textContent || "").trim().toLowerCase();
					return (t.includes('номер') || t.includes('phone') || t.includes('по телефону')) && el.children.length < 3;
				});
				if (phoneBtn) {
					phoneBtn.click();
					return "CLICKED";
				}
				return "NOT_FOUND";
			})()`, &clickRes))

			if clickRes == "CLICKED" {
				log.Printf("[Go Chromedp SUCCESS #%d]: CLICKED_PHONE_BTN", attempt+1)
			}
		}

		time.Sleep(500 * time.Millisecond)
	}

	if !phoneBtnFound {
		log.Printf("[Go Chromedp Error] Could not find phone login button or input field after 60 seconds")
		if ctrlRoom != "" {
			sendEncryptedNotice(ctxTask, ctrlRoom, "Ошибка: страница авторизации не загрузилась корректно (кнопка входа не найдена). Попробуйте позже.")
		}
		var htmlContent string
		_ = chromedp.Run(ctx, chromedp.OuterHTML("html", &htmlContent))
		_ = os.WriteFile("/tmp/cdp_failed.html", []byte(htmlContent), 0644)
		sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step2_failed.png", "Ошибка: форма не загружена")
		return
	}

	// Enter phone number and submit the form.
	step2Notice := fmt.Sprintf("[2/4] Ввод номера телефона %s...", rawPhone)
	step2Caption := "Скриншот [2/4]: Введен номер телефона"
	if isRegistration {
		step2Notice = fmt.Sprintf("[2/5] Ввод номера телефона %s...", rawPhone)
		step2Caption = "Скриншот [2/5]: Введен номер телефона"
	}
	if ctrlRoom != "" {
		sendEncryptedNotice(ctxTask, ctrlRoom, step2Notice)
	}

	if err := chromedp.Run(ctx,
		chromedp.WaitVisible(`input`, chromedp.ByQuery),
		chromedp.Focus(`input`, chromedp.ByQuery),
		chromedp.SendKeys(`input`, phone, chromedp.ByQuery),
		chromedp.Evaluate(`(function() {
			let input = document.querySelector('input');
			if (input) {
				input.dispatchEvent(new Event('input', { bubbles: true }));
				input.dispatchEvent(new Event('change', { bubbles: true }));
			}
		})()`, nil),
	); err == nil {
		log.Printf("[Go Chromedp] Typed phone via SendKeys + Event dispatch")

		sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step2_phone_form.png", step2Caption)

		// Click Continue / Sign in.
		var clickSubmitRes string
		clickSubmitScript := `(function() {
			let btns = Array.from(document.querySelectorAll('button, [role="button"], input[type="submit"]'));
			let submitBtn = btns.find(el => {
				let t = (el.textContent || "").trim().toLowerCase();
				return t.includes('продолжить') || (t.includes('войти') && !t.includes('qr')) || t.includes('далее') || el.type === 'submit';
			});
			if (submitBtn) {
				submitBtn.click();
				return "CLICKED_SUBMIT: " + submitBtn.textContent.trim();
			}
			return "NO_SUBMIT_BUTTON";
		})()`

		for submitAttempt := 0; submitAttempt < 5; submitAttempt++ {
			_ = chromedp.Run(ctx,
				chromedp.SendKeys(`input`, "\r", chromedp.ByQuery),
				chromedp.Evaluate(clickSubmitScript, &clickSubmitRes),
			)
			log.Printf("[Go Chromedp Submit Attempt %d]: %s", submitAttempt+1, clickSubmitRes)
			if strings.HasPrefix(clickSubmitRes, "CLICKED_") {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		log.Printf("[Go Chromedp] Waiting for transition to Captcha or OTP form...")
		var pageTransitioned bool
		for waitTransition := 0; waitTransition < 20; waitTransition++ {
			_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
				let inputs = Array.from(document.querySelectorAll('input')).filter(i => i.type !== 'checkbox' && i.type !== 'hidden');
				let hasCaptcha = document.querySelector('iframe[src*="captcha"], iframe[src*="id.vk.ru"]');
				let text = document.body.innerText.toLowerCase();
				return inputs.length >= 6 || hasCaptcha !== null || text.includes('введите код из смс') || text.includes('мы отправили код') || text.includes('код из смс');
			})()`, &pageTransitioned))
			if pageTransitioned {
				log.Printf("[Go Chromedp SUCCESS] Transitioned to next step (Captcha / OTP) in attempt %d", waitTransition+1)
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	} else {
		log.Printf("[Go Chromedp Error] Input element not found or error typing: %v", err)
	}

	// Check whether the SMS OTP form appeared directly without VK captcha.
	var directOTP bool
	_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
		let text = document.body.innerText.toLowerCase();
		let inputs = Array.from(document.querySelectorAll('input')).filter(i => i.type !== 'checkbox' && i.type !== 'hidden');
		let hasCaptcha = document.querySelector('iframe[src*="captcha"], iframe[src*="id.vk.ru"]');
		return (inputs.length >= 6 || text.includes('введите код из смс') || text.includes('мы отправили код') || text.includes('код из смс')) && !hasCaptcha;
	})()`, &directOTP))

	if directOTP {
		log.Printf("[Go Chromedp] OTP form appeared directly without VK Captcha!")
		step3DirectNotice := "[3/4] Номер принят, SMS-код запрошен! Введите: <code>код <шестизначный_код></code>"
		step3DirectCaption := "Скриншот [3/4]: Форма ввода SMS-кода"
		if isRegistration {
			step3DirectNotice = "[3/5] Номер принят, SMS-код запрошен! Введите: <code>код <шестизначный_код></code>"
			step3DirectCaption = "Скриншот [3/5]: Форма ввода SMS-кода"
		}
		if ctrlRoom != "" {
			sendEncryptedNotice(ctxTask, ctrlRoom, step3DirectNotice)
			sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step4_after_captcha.png", step3DirectCaption)
		}
	} else {
		step3CaptchaNotice := "[3/4] Прохождение VK Капчи..."
		if isRegistration {
			step3CaptchaNotice = "[3/5] Прохождение VK Капчи..."
		}
		if ctrlRoom != "" {
			sendEncryptedNotice(ctxTask, ctrlRoom, step3CaptchaNotice)
		}

		// Cross-origin captcha iframe (OOPIF): locate the iframe in DOM or chromedp.Targets()
		// and click its checkbox once rendered.
		captchaClicked := false
		var oopifErr error
		var captchaScreenshotTaken bool

		captchaCtx, cancelCaptcha := context.WithTimeout(ctx, 45*time.Second)

	captchaOuterLoop:
		for {
			select {
			case <-captchaCtx.Done():
				oopifErr = fmt.Errorf("timeout waiting for captcha iframe and label")
				break captchaOuterLoop
			default:
			}

			// Check whether the page already moved to the SMS OTP form.
			var otpAlreadyOnScreen bool
			otpCheckCtx, otpCheckCancel := context.WithTimeout(captchaCtx, 1*time.Second)
			_ = chromedp.Run(otpCheckCtx, chromedp.Evaluate(`(function() {
				let inputs = Array.from(document.querySelectorAll('input')).filter(i => i.type !== 'checkbox' && i.type !== 'hidden');
				let text = (document.body.innerText || '').toLowerCase();
				let hasCaptcha = document.querySelector('iframe[src*="captcha"], iframe[src*="id.vk.ru"]');
				return (inputs.length >= 6 || text.includes('отправили код') || text.includes('введите код из смс') || text.includes('код из смс')) && !hasCaptcha;
			})()`, &otpAlreadyOnScreen))
			otpCheckCancel()

			if otpAlreadyOnScreen {
				log.Printf("[Go Chromedp] OTP form already appeared during captcha wait! Exiting captcha loop immediately.")
				captchaClicked = true
				oopifErr = nil
				break captchaOuterLoop
			}

			// First locate the iframe in the main DOM and dispatch a CDP mouse click.
			var ifrBox struct {
				Found  bool    `json:"found"`
				X      float64 `json:"x"`
				Y      float64 `json:"y"`
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			}
			var ifrRaw string
			mainCheckCtx, mainCheckCancel := context.WithTimeout(captchaCtx, 2*time.Second)
			_ = chromedp.Run(mainCheckCtx, chromedp.Evaluate(`(function() {
				let ifr = document.querySelector('iframe[src*="captcha"], iframe[src*="id.vk.ru"]');
				if (!ifr) return JSON.stringify({ found: false });
				let r = ifr.getBoundingClientRect();
				return JSON.stringify({ found: true, x: r.left, y: r.top, width: r.width, height: r.height });
			})()`, &ifrRaw))
			mainCheckCancel()
			_ = json.Unmarshal([]byte(ifrRaw), &ifrBox)

			if ifrBox.Found && ifrBox.Width > 0 && ifrBox.Height > 0 {
				if !captchaScreenshotTaken {
					captchaScreenshotTaken = true
					log.Printf("[Go Chromedp] Captcha iframe found. Taking step 3 screenshot...")
					stepCaption := "Скриншот [3/4]: Прохождение VK Капчи («Я не робот»)"
					if isRegistration {
						stepCaption = "Скриншот [3/5]: Прохождение VK Капчи («Я не робот»)"
					}
					sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step3_captcha.png", stepCaption)
				}
				clickX := ifrBox.X + 36.0
				clickY := ifrBox.Y + 36.0
				if ifrBox.Height < 70 {
					clickY = ifrBox.Y + ifrBox.Height/2.0
				}
				log.Printf("[Go Chromedp] Dispatching hardware CDP mouse click to iframe at (%.1f, %.1f)...", clickX, clickY)
				_ = chromedp.Run(ctx,
					input.DispatchMouseEvent(input.MouseMoved, clickX, clickY),
					input.DispatchMouseEvent(input.MousePressed, clickX, clickY).WithButton(input.Left).WithClickCount(1),
					input.DispatchMouseEvent(input.MouseReleased, clickX, clickY).WithButton(input.Left).WithClickCount(1),
				)
				time.Sleep(1 * time.Second)
			}

			// Fallback: inspect OOPIF targets directly.
			targets, targetsErr := chromedp.Targets(captchaCtx)
			if targetsErr != nil {
				debugLog("[Go Chromedp] Targets error: %v", targetsErr)
				time.Sleep(1 * time.Second)
				continue
			}

			var activeTargetID string
			var activeTargetCtx context.Context
			foundIframe := false
			for _, t := range targets {
				if (t.Type != "iframe" && t.Type != "page") || (!strings.Contains(t.URL, "vk") && !strings.Contains(t.URL, "captcha")) {
					continue
				}
				debugLog("[Go Chromedp] Found captcha target: %s (%s)", t.TargetID, t.URL[:min(80, len(t.URL))])
				foundIframe = true

				if activeTargetID != string(t.TargetID) {
					activeTargetID = string(t.TargetID)
					activeTargetCtx, _ = chromedp.NewContext(cdpCtx, chromedp.WithTargetID(t.TargetID))
				}

				innerCtx, innerCancel := context.WithTimeout(activeTargetCtx, 2*time.Second)
				var captchaReady bool
				_ = chromedp.Run(innerCtx, chromedp.Evaluate(`(function() {
					let el = document.querySelector(
						'.vkc__Checkbox-module__Checkbox, ' +
						'#not-robot-captcha-checkbox, ' +
						'label.vkc__Checkbox-module__Checkbox, ' +
						'input[type="checkbox"]'
					);
					if (!el) {
						let labels = Array.from(document.querySelectorAll('label, span, div'));
						el = labels.find(s => (s.textContent||"").toLowerCase().includes("робот"));
					}
					if (el) {
						let rect = el.getBoundingClientRect();
						return rect.width > 0 && rect.height > 0;
					}
					return false;
				})()`, &captchaReady))

				if captchaReady {
					var clicked string
					_ = chromedp.Run(innerCtx, chromedp.Evaluate(`(function() {
						let el = document.querySelector(
							'.vkc__Checkbox-module__Checkbox, ' +
							'#not-robot-captcha-checkbox, ' +
							'label.vkc__Checkbox-module__Checkbox, ' +
							'input[type="checkbox"]'
						);
						if (!el) {
							let labels = Array.from(document.querySelectorAll('label, span, div'));
							el = labels.find(s => (s.textContent||"").toLowerCase().includes("робот"));
						}
						if (el) {
							el.click();
							return "CLICKED";
						}
						return "NOT_FOUND";
					})()`, &clicked))

					if clicked == "CLICKED" {
						log.Printf("[Go Chromedp SUCCESS] Captcha checkbox clicked via OOPIF!")
						captchaClicked = true
						cancelCaptcha()
						innerCancel()
						break captchaOuterLoop
					}
				}
				innerCancel()
			}

			if !foundIframe {
				debugLog("[Go Chromedp] No captcha iframe target yet, waiting...")
			}
			time.Sleep(1 * time.Second)
		}
		cancelCaptcha()

		if oopifErr != nil {
			log.Printf("[Go Chromedp Warning] Captcha wait loop ended: %v", oopifErr)
		}

		// Wait up to 15s for the SMS OTP inputs to appear after captcha.
		var otpAppeared bool
		for checkAttempt := 0; checkAttempt < 15; checkAttempt++ {
			_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
				let inputs = Array.from(document.querySelectorAll('input')).filter(i => i.type !== 'checkbox' && i.type !== 'hidden');
				let text = (document.body.innerText || '').toLowerCase();
				let hasCaptcha = document.querySelector('iframe[src*="captcha"], iframe[src*="id.vk.ru"]');
				return (inputs.length >= 6 || text.includes('введите код из смс') || text.includes('мы отправили код') || text.includes('код из смс')) && !hasCaptcha;
			})()`, &otpAppeared))
			if otpAppeared {
				break
			}
			time.Sleep(1 * time.Second)
		}

		if ctrlRoom != "" {
			if otpAppeared {
				stepOtpNotice := "[4/4] VK Капча пройдена! SMS-код запрошен. Введите: <code>код <шестизначный_код></code>"
				stepOtpCaption := "Скриншот [4/4]: Форма ввода SMS-кода"
				if isRegistration {
					stepOtpNotice = "[4/5] VK Капча пройдена! SMS-код запрошен. Введите: <code>код <шестизначный_код></code>"
					stepOtpCaption = "Скриншот [4/5]: Форма ввода SMS-кода"
				}
				sendEncryptedNotice(ctxTask, ctrlRoom, stepOtpNotice)
				sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step4_after_captcha.png", stepOtpCaption)
			} else if captchaClicked {
				retryCmd := "вход <номер>"
				if isRegistration {
					retryCmd = "регистрация <номер>"
				}
				sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("[!] Капча кликнута, но VK не принял — возможно, бот-детект. Попробуйте ещё раз: <code>%s</code>", retryCmd))
				sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step4_after_captcha_failed.png", "Скриншот [!]: VK не принял капчу")
			} else {
				retryCmd := "вход <номер>"
				if isRegistration {
					retryCmd = "регистрация <номер>"
				}
				sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("[!] Капча не найдена / тайм-аут. Попробуйте ещё раз: <code>%s</code>", retryCmd))
				sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_step4_after_captcha_failed.png", "Скриншот [!]: Капча не пройдена")
			}
		}
	}

	log.Printf("[Go Chromedp] Waiting for SMS code via SetPendingSMSCode for user %s...", mxid)
	codeEntered := false
	var capturedToken string

	startTime := time.Now()
	for time.Since(startTime) < 170*time.Second {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if !codeEntered {
			sess.mu.Lock()
			smsCode := sess.smsCode
			sess.mu.Unlock()

			if smsCode != "" && len(smsCode) == 6 {
				log.Printf("[Go Chromedp] Entering 6-digit SMS code (len=%d) into OTP input boxes for %s...", len(smsCode), mxid)
				var enterCodeScript = fmt.Sprintf(`(function() {
					let inputs = Array.from(document.querySelectorAll('input'));
					if (inputs.length >= 6) {
						let code = "%s";
						let nativeSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set;
						for (let i = 0; i < 6 && i < inputs.length; i++) {
							let inp = inputs[i];
							inp.focus();
							nativeSetter.call(inp, code[i]);
							inp.dispatchEvent(new Event('input', { bubbles: true }));
							inp.dispatchEvent(new Event('change', { bubbles: true }));
							inp.dispatchEvent(new KeyboardEvent('keydown', { key: code[i], code: 'Digit' + code[i], bubbles: true }));
							inp.dispatchEvent(new KeyboardEvent('keyup', { key: code[i], code: 'Digit' + code[i], bubbles: true }));
						}
						let btns = Array.from(document.querySelectorAll('button, a, [role="button"]'));
						let submitBtn = btns.find(b => {
							let t = (b.textContent || "").trim().toLowerCase();
							return t.includes('продолжить') || t.includes('войти') || t.includes('далее') || t.includes('continue') || t.includes('confirm');
						});
						if (submitBtn) {
							submitBtn.click();
						}
						return "OTP_ENTERED_WITH_SETTER";
					}
					return "NO_INPUTS";
				})()`, smsCode)

				var otpRes string
				_ = chromedp.Run(ctx, chromedp.Evaluate(enterCodeScript, &otpRes))
				log.Printf("[Go Chromedp] OTP enter result: %s", otpRes)

				if ctrlRoom != "" {
					sendEncryptedNotice(ctxTask, ctrlRoom, "Код введён. Проверка авторизации...")
				}
				codeEntered = true

				checkScript := `(function() {
					let direct = localStorage.getItem('__oneme_auth');
					if (direct && direct !== 'null') {
						return JSON.stringify({ status: 'SUCCESS', token: direct });
					}
					for (let i = 0; i < localStorage.length; i++) {
						let k = localStorage.key(i);
						let v = localStorage.getItem(k);
						if (v && v.includes('token') && v.includes('viewerId')) {
							return JSON.stringify({ status: 'SUCCESS', token: v });
						}
					}

					let bodyText = (document.body.innerText || '').toLowerCase();
					let errorKeywords = ['неверный код', 'неверный пароль', 'неверный', 'неправильный код', 'неправильный пароль', 'неправильный', 'истёк', 'истек', 'попробуйте позже', 'лимит', 'заблокирован', 'слишком много'];
					for (let kw of errorKeywords) {
						if (bodyText.includes(kw)) {
							let errEl = document.querySelector('.vkc__PureCell__text, [class*="error"], [class*="Error"], [role="alert"]');
							let errText = errEl ? (errEl.textContent || '').trim() : '';
							if (!errText) {
								let lines = bodyText.split('\n').map(s => s.trim()).filter(Boolean);
								let matched = lines.find(l => l.includes(kw));
								errText = matched || kw;
							}
							return JSON.stringify({ status: 'ERROR', error: errText });
						}
					}

					let pwdInput = document.querySelector('input[type="password"]');
					if (pwdInput) {
						return JSON.stringify({ status: '2FA_PASSWORD' });
					}

					if (bodyText.includes('введите пароль') || bodyText.includes('пароль уч')) {
						return JSON.stringify({ status: '2FA_PASSWORD' });
					}

					let hasFirstName = document.querySelector('input[placeholder*="Имя"], input[name*="firstName"], input[name*="first_name"]');
					let hasNamesTitle = bodyText.includes('как вас зовут');
					if (hasFirstName || hasNamesTitle) {
						return JSON.stringify({ status: 'REGISTRATION_NAMES' });
					}

					let hasAvatarStep = bodyText.includes('добавьте ваше фото') || bodyText.includes('фото профиля') || bodyText.includes('выберите фото');
					if (hasAvatarStep) {
						return JSON.stringify({ status: 'AVATAR_STEP' });
					}

					let hasRegDisabled = bodyText.includes('скачайте max на мобильный') || bodyText.includes('регистрация недоступна в веб') || bodyText.includes('registration.disabled');
					if (hasRegDisabled) {
						return JSON.stringify({ status: 'REG_DISABLED' });
					}

					if (bodyText.includes('установите пароль') || bodyText.includes('пароль для входа') || bodyText.includes('нет доступа к устройству')) {
						return JSON.stringify({ status: 'PASSWORD_SETUP_REQUIRED' });
					}

					return JSON.stringify({ status: 'WAITING' });
				})()`

				var nameSubmitted bool
				var avatarHandled bool
				checkStart := time.Now()
				for time.Since(checkStart) < 60*time.Second {
					select {
					case <-ctx.Done():
						return
					default:
					}

					var checkRaw string
					errCheck := chromedp.Run(ctx, chromedp.Evaluate(checkScript, &checkRaw))
					if errCheck == nil && checkRaw != "" {
						var checkRes struct {
							Status string `json:"status"`
							Token  string `json:"token"`
							Error  string `json:"error"`
						}
						if errUnmarshal := json.Unmarshal([]byte(checkRaw), &checkRes); errUnmarshal == nil {
							switch checkRes.Status {
							case "SUCCESS":
								log.Printf("[Go Chromedp SUCCESS] Extracted auth payload via explicit wait (%s) for %s", redactSecret(checkRes.Token), mxid)
								capturedToken = checkRes.Token
								break
							case "ERROR":
								log.Printf("[Go Chromedp ERROR] OTP validation failed on page: %s", checkRes.Error)
								if ctrlRoom != "" {
									retryCmd := "вход <номер>"
									if isRegistration {
										retryCmd = "регистрация <номер>"
									}
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_otp_error.png", "Скриншот: Ошибка проверки кода")
									sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("Ошибка авторизации в MAX: %s.<br/>Скриншот экрана отправлен выше. Попробуйте запросить новый код: <code>%s</code>", checkRes.Error, retryCmd))
								}
								return
							case "REG_DISABLED":
								log.Printf("[Go Chromedp] Web registration is disabled by MAX")
								if ctrlRoom != "" {
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_reg_disabled.png", "Скриншот: Регистрация в веб недоступна")
									sendEncryptedNotice(ctxTask, ctrlRoom, "<b>Регистрация в веб-версии недоступна:</b><br/>Сервис MAX запрещает регистрацию новых номеров через браузер.<br/>Пожалуйста, скачайте официальное мобильное приложение MAX на телефон, зарегистрируйтесь, а затем выполните вход командой: <code>вход &lt;номер&gt;</code>.")
								}
								return
							case "REGISTRATION_NAMES":
								if nameSubmitted {
									log.Printf("[Go Chromedp] Names already submitted, ensuring submit button is clicked...")
									_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
										let btn = document.querySelector('button[type="submit"]:not([disabled])') || Array.from(document.querySelectorAll('button:not([disabled])')).find(b => (b.textContent||'').includes('Продолжить'));
										if (btn) {
											btn.click();
											if (btn.form) { try { btn.form.requestSubmit(btn); } catch(e) {} }
										}
									})()`, nil))
									continue
								}

								log.Printf("[Go Chromedp] Registration names screen detected")
								if ctrlRoom != "" {
									stepCaption := "Скриншот [4/5]: Регистрация нового аккаунта"
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_reg_names.png", stepCaption)
									sendEncryptedNotice(ctxTask, ctrlRoom, "<b>Регистрация нового аккаунта в MAX:</b><br/>Укажите ваше имя и фамилию командой:<br/><code>имя &lt;Имя&gt; [Фамилия]</code><br/><i>(Например: <code>имя Иван Иванов</code> или <code>имя Иван</code>. Ожидание 3 минуты).</i>")
								}

								nameWaitStart := time.Now()
								var firstName, lastName string
								for time.Since(nameWaitStart) < 180*time.Second {
									select {
									case <-ctxTask.Done():
										return
									case <-ctx.Done():
										return
									default:
									}
									sess.mu.Lock()
									if sess.firstName != "" {
										firstName = sess.firstName
										lastName = sess.lastName
										sess.firstName = ""
										sess.lastName = ""
									}
									sess.mu.Unlock()

									if firstName != "" {
										break
									}
									time.Sleep(1 * time.Second)
								}

								if firstName == "" {
									log.Printf("[Go Chromedp] Timeout waiting for registration names.")
									if ctrlRoom != "" {
										retryCmd := "регистрация <номер>"
										sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("Время ожидания ввода имени истекло. Попробуйте снова командой: <code>%s</code>", retryCmd))
									}
									return
								}

								log.Printf("[Go Chromedp] Submitting registration names: %s %s", firstName, lastName)
								_ = chromedp.Run(ctx,
									chromedp.Focus(`input[placeholder*="Имя"]`, chromedp.ByQuery),
									chromedp.SendKeys(`input[placeholder*="Имя"]`, firstName, chromedp.ByQuery),
								)
								if lastName != "" {
									_ = chromedp.Run(ctx,
										chromedp.Focus(`input[placeholder*="Фамилия"]`, chromedp.ByQuery),
										chromedp.SendKeys(`input[placeholder*="Фамилия"]`, lastName, chromedp.ByQuery),
									)
								}

								_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
									let inps = document.querySelectorAll('input[type="text"]');
									inps.forEach(inp => {
										inp.dispatchEvent(new Event('input', { bubbles: true }));
										inp.dispatchEvent(new Event('change', { bubbles: true }));
									});
								})()`, nil))

								btnSelector := `button[type="submit"]:not([disabled])`
								waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
								errWait := chromedp.Run(waitCtx,
									chromedp.WaitReady(btnSelector, chromedp.ByQuery),
									chromedp.Click(btnSelector, chromedp.ByQuery),
								)
								waitCancel()
								if errWait != nil {
									log.Printf("[Go Chromedp Warning] WaitReady/Click failed: %v, fallback to JS click", errWait)
									_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
										let btn = document.querySelector('button[type="submit"]') || Array.from(document.querySelectorAll('button')).find(b => (b.textContent||'').includes('Продолжить'));
										if (btn) {
											btn.click();
											if (btn.form) { try { btn.form.requestSubmit(btn); } catch(e) {} }
										}
									})()`, nil))
								} else {
									log.Printf("[Go Chromedp SUCCESS] Clicked active submit button via native CDP")
								}

								nameSubmitted = true
								if ctrlRoom != "" {
									sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("Имя «%s %s» отправлено. Переход к следующему шагу...", firstName, lastName))
								}
								checkStart = time.Now()

							case "AVATAR_STEP":
								if avatarHandled {
									_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
										let btns = Array.from(document.querySelectorAll('button, a, [role="button"]'));
										let submitBtn = btns.find(b => (b.textContent || "").trim().toLowerCase().includes('начать общение') && !b.disabled);
										if (submitBtn) {
											submitBtn.click();
											return "START_CHAT_RETRY";
										}
										return "NONE";
									})()`, nil))
									checkStart = time.Now()
									time.Sleep(1 * time.Second)
									continue
								}
								avatarHandled = true
								log.Printf("[Go Chromedp] Registration avatar screen detected")
								if ctrlRoom != "" {
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_reg_avatar.png", "Скриншот [5/5]: Добавление фото профиля")
									sendEncryptedNotice(ctxTask, ctrlRoom, "<b>Шаг 3/3: Фото профиля (необязательно)</b><br/>Отправьте фотографию в этот чат или напишите <code>пропустить</code> (автопропуск через 60 секунд).")
								}

								avatarChan := make(chan string, 1)
								sess.mu.Lock()
								sess.pendingAvatarChan = avatarChan
								sess.isWaitingForAvatar = true
								sess.mu.Unlock()

								avatarWaitStart := time.Now()
								var chosenAvatarPath string
							avatarLoop:
								for time.Since(avatarWaitStart) < 60*time.Second {
									select {
									case <-ctxTask.Done():
										return
									case <-ctx.Done():
										return
									case res := <-avatarChan:
										chosenAvatarPath = res
										break avatarLoop
									case <-time.After(500 * time.Millisecond):
									}
								}

								sess.mu.Lock()
								sess.isWaitingForAvatar = false
								sess.pendingAvatarChan = nil
								sess.mu.Unlock()

								if chosenAvatarPath != "" && chosenAvatarPath != "SKIP" {
									log.Printf("[Go Chromedp] Uploading avatar file: %s", chosenAvatarPath)
									if ctrlRoom != "" {
										sendEncryptedNotice(ctxTask, ctrlRoom, "Загружаем фото профиля в MAX...")
									}
									errUpload := chromedp.Run(ctx,
										chromedp.SetUploadFiles(`input[type="file"]`, []string{chosenAvatarPath}, chromedp.ByQuery),
									)
									if errUpload != nil {
										log.Printf("[Go Chromedp Warning] SetUploadFiles failed: %v", errUpload)
									} else {
										log.Printf("[Go Chromedp SUCCESS] Avatar file uploaded via SetUploadFiles")
										waitStartChatCtx, cancelStartChat := context.WithTimeout(ctx, 10*time.Second)
										errClickChat := chromedp.Run(waitStartChatCtx,
											chromedp.WaitReady(`//button[contains(normalize-space(.), "Начать общение") and not(@disabled)]`, chromedp.BySearch),
											chromedp.Click(`//button[contains(normalize-space(.), "Начать общение") and not(@disabled)]`, chromedp.BySearch),
										)
										cancelStartChat()
										if errClickChat != nil {
											log.Printf("[Go Chromedp Warning] WaitReady/Click for 'Начать общение': %v, fallback to JS click", errClickChat)
											_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
												let btns = Array.from(document.querySelectorAll('button, a, [role="button"]'));
												let submitBtn = btns.find(b => (b.textContent || "").trim().toLowerCase().includes('начать общение') && !b.disabled);
												if (submitBtn) {
													submitBtn.click();
													return "START_CHAT_CLICKED";
												}
												return "NO_START_CHAT_BTN";
											})()`, nil))
										} else {
											log.Printf("[Go Chromedp SUCCESS] Clicked active 'Начать общение' button via native CDP")
										}
									}
									_ = os.Remove(chosenAvatarPath)
								} else {
									log.Printf("[Go Chromedp] Skipping avatar step...")
									if ctrlRoom != "" {
										sendEncryptedNotice(ctxTask, ctrlRoom, "Пропускаем шаг фото профиля...")
									}
									_ = chromedp.Run(ctx, chromedp.Evaluate(`(function() {
										let btns = Array.from(document.querySelectorAll('button, a, [role="button"]'));
										let skipBtn = btns.find(b => (b.textContent || "").trim().toLowerCase().includes('пропустить') && !b.disabled);
										if (skipBtn) {
											skipBtn.click();
											return "SKIPPED";
										}
										return "SKIP_NOT_FOUND";
									})()`, nil))
								}
								checkStart = time.Now()

								// Reset token wait timer after submitting the profile name.
								checkStart = time.Now()
							case "PASSWORD_SETUP_REQUIRED":
								log.Printf("[Go Chromedp] MAX requires 2FA password to be set up on existing device")
								if ctrlRoom != "" {
									retryCmd := "вход <номер>"
									if isRegistration {
										retryCmd = "регистрация <номер>"
									}
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_pwd_setup.png", "Скриншот: Требуется установка пароля")
									sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("<b>Вход не завершен:</b> Сервер MAX требует установить облачный пароль.<br/><br/>Для безопасности MAX запрещает вход в веб-клиент без установленного пароля учетной записи.<br/>1. Откройте мобильное приложение MAX на телефоне.<br/>2. Перейдите в: <b>Настройки → Безопасность → Пароль для входа</b> и установите пароль.<br/>3. Повторите вход командой: <code>%s</code>.<br/><i>(Бот введёт СМС-код, затем попросит ввести созданный пароль и сразу завершит авторизацию).</i>", retryCmd))
								}
								return
							case "2FA_PASSWORD":
								log.Printf("[Go Chromedp 2FA] 2FA password requested by account.")
								if ctrlRoom != "" {
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_2fa_pwd.png", "Скриншот: Требуется пароль учетной записи")
									sendEncryptedNotice(ctxTask, ctrlRoom, "Для вашей учетной записи MAX/VK ID требуется ввод пароля (двухфакторная аутентификация).<br/>Введите: <code>пароль &lt;ваш_пароль&gt;</code> (сообщение будет автоматически удалено мостом из комнаты). Ожидание 2 минуты.")
								}

								pwdWaitStart := time.Now()
								var enteredPwd string
								for time.Since(pwdWaitStart) < 120*time.Second {
									select {
									case <-ctx.Done():
										return
									default:
									}
									sess.mu.Lock()
									if sess.twoFAPassword != "" {
										enteredPwd = sess.twoFAPassword
										sess.twoFAPassword = ""
									}
									sess.mu.Unlock()

									if enteredPwd != "" {
										break
									}
									time.Sleep(1 * time.Second)
								}

								if enteredPwd == "" {
									log.Printf("[Go Chromedp 2FA] Timeout waiting for 2FA password.")
									if ctrlRoom != "" {
										sendEncryptedNotice(ctxTask, ctrlRoom, "Время ожидания ввода пароля истекло. Попробуйте снова: <code>вход &lt;номер&gt;</code>")
									}
									return
								}

								if ctrlRoom != "" {
									sendEncryptedNotice(ctxTask, ctrlRoom, "Пароль получен, вводим в форму...")
								}

								enterPwdScript := fmt.Sprintf(`(function() {
									let inp = document.querySelector('input[type="password"]');
									if (!inp) {
										return "NO_PWD_INPUT";
									}
									let nativeSetter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set;
									nativeSetter.call(inp, %s);
									inp.dispatchEvent(new Event('input', { bubbles: true }));
									inp.dispatchEvent(new Event('change', { bubbles: true }));
									inp.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true }));
									inp.dispatchEvent(new KeyboardEvent('keyup', { bubbles: true }));

									let btns = Array.from(document.querySelectorAll('button, a, [role="button"]'));
									let submitBtn = btns.find(b => {
										let t = (b.textContent || "").trim().toLowerCase();
										return t.includes('продолжить') || t.includes('войти') || t.includes('далее') || t.includes('continue') || t.includes('confirm');
									});
									if (submitBtn) {
										submitBtn.click();
										return "PWD_ENTERED_CLICKED";
									}
									return "PWD_ENTERED_NO_BTN";
								})()`, strconv.Quote(enteredPwd))

								var pwdRes string
								_ = chromedp.Run(ctx, chromedp.Evaluate(enterPwdScript, &pwdRes))
								log.Printf("[Go Chromedp 2FA] Enter password result: %s", pwdRes)

								// Wait up to 30s for the password submission result.
								pwdCheckStart := time.Now()
								for time.Since(pwdCheckStart) < 30*time.Second {
									select {
									case <-ctx.Done():
										return
									default:
									}

									var checkPwdRaw string
									errCheckPwd := chromedp.Run(ctx, chromedp.Evaluate(checkScript, &checkPwdRaw))
									if errCheckPwd == nil && checkPwdRaw != "" {
										var checkPwdRes struct {
											Status string `json:"status"`
											Token  string `json:"token"`
											Error  string `json:"error"`
										}
										if errUnmarshal := json.Unmarshal([]byte(checkPwdRaw), &checkPwdRes); errUnmarshal == nil {
											switch checkPwdRes.Status {
											case "SUCCESS":
												log.Printf("[Go Chromedp SUCCESS] Extracted auth payload after 2FA password (%s) for %s", redactSecret(checkPwdRes.Token), mxid)
												capturedToken = checkPwdRes.Token
												break
											case "ERROR":
												log.Printf("[Go Chromedp ERROR] 2FA password validation failed: %s", checkPwdRes.Error)
												if ctrlRoom != "" {
													sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_pwd_error.png", "Скриншот: Ошибка ввода пароля")
													sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("Ошибка ввода пароля в MAX: %s.<br/>Скриншот экрана отправлен выше. Попробуйте заново: <code>вход &lt;номер&gt;</code>", checkPwdRes.Error))
												}
												return
											}
										}
									}
									if capturedToken != "" {
										break
									}
									time.Sleep(500 * time.Millisecond)
								}

								if capturedToken != "" {
									break
								}

								if ctrlRoom != "" {
									sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_pwd_timeout.png", "Скриншот: Страница после ввода пароля")
									sendEncryptedNotice(ctxTask, ctrlRoom, "Время ожидания после ввода пароля истекло. Проверьте скриншот выше.")
								}
								return
							}
						}
					}

					if capturedToken != "" {
						break
					}
					time.Sleep(500 * time.Millisecond)
				}

				if capturedToken == "" {
					log.Printf("[Go Chromedp TIMEOUT] Token was not received within 35s after code entry.")
					if ctrlRoom != "" {
						sess.takeScreenshotAndSend(ctx, ctrlRoom, "/tmp/cdp_otp_timeout.png", "Скриншот: Страница при ожидании проверки")
						sendEncryptedNotice(ctxTask, ctrlRoom, "Время ожидания подтверждения кода истекло. Проверьте скриншот выше или запросите новый код: <code>вход &lt;номер&gt;</code>")
					}
					return
				}

				break
			}
		}

		time.Sleep(1 * time.Second)
	}

	if capturedToken != "" {
		var tokenMap map[string]interface{}
		if err := json.Unmarshal([]byte(capturedToken), &tokenMap); err == nil {
			tok, _ := tokenMap["token"].(string)
			var vid int64
			if v, ok := tokenMap["viewerId"].(int64); ok {
				vid = v
			} else if vFloat, ok := tokenMap["viewerId"].(float64); ok {
				vid = int64(vFloat)
			}

			if tok != "" {
				if u != nil {
					u.mu.Lock()
					u.Token = tok
					u.MaxViewerID = vid
					u.Phone = rawPhone
					if u.DeviceID == "" {
						u.DeviceID = generateMaxDeviceID()
					}
					u.IsAuthed = true
					u.mu.Unlock()
					_ = u.SaveToDB()
					_ = u.StartClient(context.Background())
				}
				if ctrlRoom != "" {
					if isRegistration {
						sendEncryptedNotice(ctxTask, ctrlRoom, "<b>Регистрация успешно завершена!</b> Новый аккаунт MAX создан, сессия сохранена, мост подключен.")
					} else {
						sendEncryptedNotice(ctxTask, ctrlRoom, "<b>Авторизация успешно завершена!</b> Сессия сохранена, мост подключен.")
					}
					if u != nil {
						go maybePromptVerificationForUser(context.Background(), ctrlRoom, u.MXID)
					}
				}
				if u != nil {
					go ensureSpaceAndPortalsForUser(context.Background(), u, true)
				}
			}
		}
	} else if !codeEntered {
		log.Printf("[Go Chromedp TIMEOUT] Session token was not captured (code was never entered).")
		if ctrlRoom != "" {
			retryCmd := "вход <номер>"
			if isRegistration {
				retryCmd = "регистрация <номер>"
			}
			sendEncryptedNotice(ctxTask, ctrlRoom, fmt.Sprintf("Время ожидания ввода кода истекло. Попробуйте снова: <code>%s</code>", retryCmd))
		}
	}
}
