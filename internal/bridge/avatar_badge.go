package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unicode/utf8"

	_ "golang.org/x/image/webp"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

//go:embed assets/font.ttf
var embeddedFontTTF []byte

//go:embed assets/max_logo.png
var embeddedMaxLogoPNG []byte

//go:embed assets/saved_messages.png
var embeddedSavedMessagesPNG []byte

var (
	parsedFontOnce     sync.Once
	parsedFont         *opentype.Font
	rawLogoOnce        sync.Once
	rawLogo            image.Image
	badgedMXCCache     sync.Map // key: targetID or roomID -> mxc string
	currentRoomAvatars sync.Map // key: roomID -> badged mxc string currently set on room
	roomAvatarLocks    sync.Map // key: roomID -> *sync.Mutex
)

func getRoomAvatarLock(roomID id.RoomID) *sync.Mutex {
	val, _ := roomAvatarLocks.LoadOrStore(roomID, &sync.Mutex{})
	return val.(*sync.Mutex)
}

type MaxGradient struct {
	Start color.RGBA
	End   color.RGBA
}

var maxGradients = []MaxGradient{
	// 0: Orchid (Pink) #fa82ba -> #e74aa6
	{Start: color.RGBA{0xFA, 0x82, 0xBA, 0xFF}, End: color.RGBA{0xE7, 0x4A, 0xA6, 0xFF}},
	// 1: Tangerine (Orange) #ffb381 -> #e5782d
	{Start: color.RGBA{0xFF, 0xB3, 0x81, 0xFF}, End: color.RGBA{0xE5, 0x78, 0x2D, 0xFF}},
	// 2: Malachite (Cyan) #1bd6e3 -> #27a5c8
	{Start: color.RGBA{0x1B, 0xD6, 0xE3, 0xFF}, End: color.RGBA{0x27, 0xA5, 0xC8, 0xFF}},
	// 3: Dark Sky (Blue) #79bcff -> #4289ed
	{Start: color.RGBA{0x79, 0xBC, 0xFF, 0xFF}, End: color.RGBA{0x42, 0x89, 0xED, 0xFF}},
	// 4: Lilac (Purple) #9b90fe -> #6746ec
	{Start: color.RGBA{0x9B, 0x90, 0xFE, 0xFF}, End: color.RGBA{0x67, 0x46, 0xEC, 0xFF}},
}

var savedDialogGradient = MaxGradient{
	Start: color.RGBA{0x00, 0x7A, 0xFF, 0xFF},
	End:   color.RGBA{0x00, 0x7A, 0xFF, 0xFF},
}

func getGradientForTarget(targetID int64, name string) MaxGradient {
	if targetID == 0 {
		if name == "" {
			return savedDialogGradient
		}
		var hash uint32 = 5381
		for _, b := range []byte(name) {
			hash = ((hash << 5) + hash) + uint32(b)
		}
		return maxGradients[hash%uint32(len(maxGradients))]
	}
	absID := targetID
	if absID < 0 {
		absID = -absID
	}
	return maxGradients[absID%int64(len(maxGradients))]
}

func getInitials(name string) string {
	parts := strings.Fields(strings.TrimSpace(name))
	if len(parts) == 0 {
		return "M"
	}
	if len(parts) == 1 {
		r, _ := utf8.DecodeRuneInString(parts[0])
		return strings.ToUpper(string(r))
	}
	r1, _ := utf8.DecodeRuneInString(parts[0])
	r2, _ := utf8.DecodeRuneInString(parts[1])
	return strings.ToUpper(string(r1) + string(r2))
}

func clamp(val, min, max float64) float64 {
	if val < min {
		return min
	}
	if val > max {
		return max
	}
	return val
}

func smoothCoverage(d, r, feather float64) float64 {
	return clamp((r+feather/2.0-d)/feather, 0.0, 1.0)
}

func bilinearSample(img image.Image, u, v float64) color.RGBA {
	bounds := img.Bounds()
	w := float64(bounds.Dx())
	h := float64(bounds.Dy())

	x := u * w
	y := v * h

	x0 := int(math.Floor(x))
	y0 := int(math.Floor(y))
	x1 := x0 + 1
	y1 := y0 + 1

	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x1 >= bounds.Max.X {
		x1 = bounds.Max.X - 1
	}
	if y1 >= bounds.Max.Y {
		y1 = bounds.Max.Y - 1
	}

	fx := x - float64(x0)
	fy := y - float64(y0)

	c00 := img.At(x0, y0)
	c10 := img.At(x1, y0)
	c01 := img.At(x0, y1)
	c11 := img.At(x1, y1)

	r00, g00, b00, _ := c00.RGBA()
	r10, g10, b10, _ := c10.RGBA()
	r01, g01, b01, _ := c01.RGBA()
	r11, g11, b11, _ := c11.RGBA()

	topR := float64(r00)*(1-fx) + float64(r10)*fx
	topG := float64(g00)*(1-fx) + float64(g10)*fx
	topB := float64(b00)*(1-fx) + float64(b10)*fx

	botR := float64(r01)*(1-fx) + float64(r11)*fx
	botG := float64(g01)*(1-fx) + float64(g11)*fx
	botB := float64(b01)*(1-fx) + float64(b11)*fx

	rVal := (topR*(1-fy) + botR*fy) / 65535.0 * 255.0
	gVal := (topG*(1-fy) + botG*fy) / 65535.0 * 255.0
	bVal := (topB*(1-fy) + botB*fy) / 65535.0 * 255.0

	return color.RGBA{
		R: uint8(clamp(rVal, 0, 255)),
		G: uint8(clamp(gVal, 0, 255)),
		B: uint8(clamp(bVal, 0, 255)),
		A: 255,
	}
}

// GenerateBadgedAvatar renders a 1024x1024 avatar with an anti-aliased MAX badge overlay.
func GenerateBadgedAvatar(rawPhotoBytes []byte, name string, targetID int64) ([]byte, error) {
	rawLogoOnce.Do(func() {
		if len(embeddedMaxLogoPNG) > 0 {
			logo, err := png.Decode(bytes.NewReader(embeddedMaxLogoPNG))
			if err == nil {
				rawLogo = logo
			}
		}
	})

	parsedFontOnce.Do(func() {
		if len(embeddedFontTTF) > 0 {
			f, err := opentype.Parse(embeddedFontTTF)
			if err == nil {
				parsedFont = f
			}
		}
	})

	size := 1024
	dst := image.NewRGBA(image.Rect(0, 0, size, size))

	// Render the base layer (photo or gradient with initials).
	if len(rawPhotoBytes) == 0 && (targetID == 0 || name == SavedMessagesTitle) {
		rawPhotoBytes = embeddedSavedMessagesPNG
	}

	var decodedPhoto image.Image
	if len(rawPhotoBytes) > 0 {
		img, _, err := image.Decode(bytes.NewReader(rawPhotoBytes))
		if err == nil {
			decodedPhoto = img
		}
	}

	if decodedPhoto != nil {
		// Center-crop photo preserving aspect ratio.
		pb := decodedPhoto.Bounds()
		pw, ph := pb.Dx(), pb.Dy()
		var srcRect image.Rectangle
		if pw > ph {
			off := (pw - ph) / 2
			srcRect = image.Rect(pb.Min.X+off, pb.Min.Y, pb.Min.X+off+ph, pb.Max.Y)
		} else {
			off := (ph - pw) / 2
			srcRect = image.Rect(pb.Min.X, pb.Min.Y+off, pb.Max.X, pb.Min.Y+off+pw)
		}
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), decodedPhoto, srcRect, xdraw.Over, nil)
	} else {
		// Diagonal gradient background with initials.
		grad := getGradientForTarget(targetID, name)
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				t := float64(x+y) / float64((size-1)*2)
				r := float64(grad.Start.R)*(1.0-t) + float64(grad.End.R)*t
				g := float64(grad.Start.G)*(1.0-t) + float64(grad.End.G)*t
				b := float64(grad.Start.B)*(1.0-t) + float64(grad.End.B)*t
				dst.Set(x, y, color.RGBA{
					R: uint8(clamp(r, 0, 255)),
					G: uint8(clamp(g, 0, 255)),
					B: uint8(clamp(b, 0, 255)),
					A: 255,
				})
			}
		}

		inits := getInitials(name)
		fontSize := 500.0
		if len([]rune(inits)) > 1 {
			fontSize = 380.0
		}

		if parsedFont != nil {
			fontFace, errFace := opentype.NewFace(parsedFont, &opentype.FaceOptions{
				Size:    fontSize,
				DPI:     72,
				Hinting: font.HintingFull,
			})
			if errFace == nil {
				drawer := &font.Drawer{
					Dst:  dst,
					Src:  image.White,
					Face: fontFace,
				}
				textAdvance := drawer.MeasureString(inits).Ceil()
				xPos := (size - textAdvance) / 2
				yPos := size/2 + int(fontSize*0.35)
				drawer.Dot = fixed.P(xPos, yPos)
				drawer.DrawString(inits)
			}
		}
	}

	// Overlay the anti-aliased MAX badge.
	if rawLogo != nil {
		badgeRadius := 150.0
		borderWidth := 16.0
		feather := 1.5

		dist := float64(size)/2.0 - badgeRadius - 24.0
		badgeCenterX := float64(size)/2.0 + dist*math.Cos(math.Pi/4.0)
		badgeCenterY := float64(size)/2.0 + dist*math.Sin(math.Pi/4.0)

		rOuter := badgeRadius + borderWidth
		rInner := badgeRadius

		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				dx := float64(x) - badgeCenterX
				dy := float64(y) - badgeCenterY
				d := math.Sqrt(dx*dx + dy*dy)

				if d > rOuter+feather {
					continue
				}

				covOuter := smoothCoverage(d, rOuter, feather)
				covInner := smoothCoverage(d, rInner, feather)
				covRing := covOuter - covInner

				bgCol := dst.At(x, y)
				br, bg, bb, _ := bgCol.RGBA()
				bgR := float64(br) / 65535.0
				bgG := float64(bg) / 65535.0
				bgB := float64(bb) / 65535.0

				u := (dx + badgeRadius) / (badgeRadius * 2.0)
				v := (dy + badgeRadius) / (badgeRadius * 2.0)
				logoCol := bilinearSample(rawLogo, u, v)
				logoR := float64(logoCol.R) / 255.0
				logoG := float64(logoCol.G) / 255.0
				logoB := float64(logoCol.B) / 255.0

				outR := bgR*(1.0-covOuter) + 1.0*covRing + logoR*covInner
				outG := bgG*(1.0-covOuter) + 1.0*covRing + logoG*covInner
				outB := bgB*(1.0-covOuter) + 1.0*covRing + logoB*covInner

				dst.Set(x, y, color.RGBA{
					R: uint8(clamp(outR*255.0, 0, 255)),
					G: uint8(clamp(outG*255.0, 0, 255)),
					B: uint8(clamp(outB*255.0, 0, 255)),
					A: 255,
				})
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// resolveTargetUserID returns the peer UserID for 1-on-1 dialogs or ChatID for groups.
func resolveTargetUserID(u *User, chatID int64) int64 {
	if chatID <= 0 {
		return chatID
	}
	if u != nil {
		if mappedUID, ok := u.ChatToUserID.Load(chatID); ok {
			if uid, okUID := mappedUID.(int64); okUID && uid > 0 {
				return uid
			}
		}
		if u.MaxViewerID != 0 {
			pID := u.MaxViewerID ^ chatID
			if pID != 0 {
				return pID
			}
		}
	}
	if AppConfig.Sync.IsolateContacts {
		return chatID
	}
	if u == nil && globalUserManager != nil {
		globalUserManager.mu.RLock()
		for _, user := range globalUserManager.users {
			if user != nil && user.MaxViewerID != 0 {
				pID := user.MaxViewerID ^ chatID
				if pID != 0 {
					globalUserManager.mu.RUnlock()
					return pID
				}
			}
		}
		globalUserManager.mu.RUnlock()
	}
	if mappedUID, ok := chatToUserID.Load(chatID); ok {
		if uid, okUID := mappedUID.(int64); okUID && uid > 0 {
			return uid
		}
	}
	return chatID
}

// normalizeAvatarURL normalizes an avatar URL for comparison and caching.
// For MAX CDN URLs (https://i.oneme.ru/i?r=<id>), it preserves the r query parameter
// and strips transient parameters and fragments.
func normalizeAvatarURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	parsed.Fragment = ""
	if rVal := parsed.Query().Get("r"); rVal != "" {
		q := url.Values{}
		q.Set("r", rVal)
		parsed.RawQuery = q.Encode()
		return parsed.String()
	}
	parsed.RawQuery = ""
	return parsed.String()
}

func fetchAvatarBytes(ctx context.Context, rawURL string) ([]byte, error) {
	if rawURL == "" || (!strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://")) {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func computeAvatarHash(photoBytes []byte) string {
	sum := sha256.Sum256(photoBytes)
	return fmt.Sprintf("%x", sum)
}

func getOrGenerateBadgedAvatarFromBytes(ctx context.Context, as *appservice.AppService, u *User, chatID int64, rawURL, title string, photoBytes []byte, skipCache bool) (string, string) {
	if title == "" {
		title = getContactTitle(chatID)
	}
	targetID := resolveTargetUserID(u, chatID)
	cleanURL := normalizeAvatarURL(rawURL)
	urlKey := fmt.Sprintf("badge:url:%d:%s:%s", targetID, cleanURL, title)

	photoHashHex := computeAvatarHash(photoBytes)
	hashKey := fmt.Sprintf("badge:hash:%d:%s:%s", targetID, photoHashHex, title)
	if !skipCache && !AppConfig.Sync.IsolateContacts {
		if cachedVal, loaded := badgedMXCCache.Load(hashKey); loaded && cachedVal != nil {
			mxcStr := cachedVal.(string)
			if cleanURL != "" {
				badgedMXCCache.Store(urlKey, mxcStr)
			}
			return mxcStr, photoHashHex
		}
	}

	badgedPNG, err := GenerateBadgedAvatar(photoBytes, title, targetID)
	if err != nil {
		log.Printf("[AvatarBadge] Failed to generate avatar for %s (ChatID=%d, TargetID=%d): %v", title, chatID, targetID, err)
		return "", photoHashHex
	}

	uploadResp, errUp := as.BotIntent().UploadBytes(ctx, badgedPNG, "image/png")
	if errUp != nil || uploadResp == nil || uploadResp.ContentURI.CUString() == "" {
		log.Printf("[AvatarBadge] Failed to upload avatar for %s: %v", title, errUp)
		return "", photoHashHex
	}

	mxcStr := string(uploadResp.ContentURI.CUString())
	badgedMXCCache.Store(hashKey, mxcStr)
	if cleanURL != "" {
		badgedMXCCache.Store(urlKey, mxcStr)
	}
	return mxcStr, photoHashHex
}

// getOrGenerateBadgedAvatarMXC returns a cached or newly generated badged avatar MXC URI.
func getOrGenerateBadgedAvatarMXC(ctx context.Context, as *appservice.AppService, chatID int64, rawURL, title string) string {
	if title == "" {
		title = getContactTitle(chatID)
	}
	targetID := resolveTargetUserID(nil, chatID)

	cleanURL := normalizeAvatarURL(rawURL)
	urlKey := fmt.Sprintf("badge:url:%d:%s:%s", targetID, cleanURL, title)
	if cleanURL != "" && !AppConfig.Sync.IsolateContacts {
		if cachedVal, loaded := badgedMXCCache.Load(urlKey); loaded && cachedVal != nil {
			return cachedVal.(string)
		}
	}

	photoBytes, _ := fetchAvatarBytes(ctx, rawURL)
	mxcStr, _ := getOrGenerateBadgedAvatarFromBytes(ctx, as, nil, chatID, rawURL, title, photoBytes, false)
	return mxcStr
}

// SetBadgedRoomAvatar generates a 1024x1024 badged avatar and applies it to the portal room if changed.
func SetBadgedRoomAvatar(ctx context.Context, as *appservice.AppService, chatID int64, rawURL, title string, roomID id.RoomID) {
	SetBadgedRoomAvatarForce(ctx, as, chatID, rawURL, title, roomID, false)
}

// SetBadgedRoomAvatarForce is like SetBadgedRoomAvatar, but forces regeneration and re-upload when force is true.
func SetBadgedRoomAvatarForce(ctx context.Context, as *appservice.AppService, chatID int64, rawURL, title string, roomID id.RoomID, force bool) {
	var u *User
	if roomID != "" {
		u = findUserByRoomID(roomID)
		if u == nil && globalDB != nil {
			if portal, err := globalDB.GetPortalByRoomID(roomID); err == nil && portal != nil && portal.ReceiverMXID != "" {
				if globalUserManager != nil {
					u = globalUserManager.GetUserByMXID(id.UserID(portal.ReceiverMXID), false)
				}
			}
		}
	}
	if roomID == "" {
		return
	}

	lock := getRoomAvatarLock(roomID)
	lock.Lock()
	defer lock.Unlock()

	isSaved := isSavedMessagesChatIDForUser(u, chatID)
	if isSaved {
		title = SavedMessagesTitle
		rawURL = ""
		if u != nil {
			removeDirectRoomMapping(u.MXID, roomID)
			curTopic := u.GetPortalTopic(chatID)
			if curTopic != "" {
				u.mu.Lock()
				u.PortalTopics[chatID] = ""
				u.PortalAvatars[chatID] = ""
				u.mu.Unlock()
				u.SavePortal(chatID)
				_, _ = as.BotIntent().SendStateEvent(ctx, roomID, event.StateTopic, "", map[string]interface{}{"topic": ""})
			}
		}
	} else if rawURL == "" && AppConfig.Sync.IsolateContacts {
		rawURL = u.privatePortalAvatar(chatID)
	} else if rawURL == "" && u != nil {
		rawURL = u.GetPortalAvatar(chatID)
		if rawURL == "" && chatID > 0 {
			var partnerID int64
			if mappedUID, ok := u.ChatToUserID.Load(chatID); ok {
				if uid, okUID := mappedUID.(int64); okUID && uid > 0 {
					partnerID = uid
					rawURL = u.GetPortalAvatar(partnerID)
				}
			}
			if rawURL == "" && u.MaxViewerID != 0 {
				partnerID = u.MaxViewerID ^ chatID
				if partnerID != 0 {
					rawURL = u.GetPortalAvatar(partnerID)
				}
			}
			if rawURL == "" {
				if mappedUID, ok := chatToUserID.Load(chatID); ok {
					partnerID = mappedUID.(int64)
					rawURL = u.GetPortalAvatar(partnerID)
				}
			}
			if rawURL == "" && partnerID != 0 && globalDB != nil {
				if _, av, err := globalDB.GetContact(partnerID); err == nil && av != "" {
					rawURL = av
				}
			}
		}
	}

	// Check existing room avatar state: in-memory cache, DB, then user cache.
	var existingBadged, lastRawAvatar, lastAvatarHash string
	if cur, ok := currentRoomAvatars.Load(roomID); ok && cur != nil && cur.(string) != "" {
		existingBadged = cur.(string)
	}

	if globalDB != nil {
		if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil {
			if existingBadged == "" && p.BadgedAvatar != "" {
				existingBadged = p.BadgedAvatar
				currentRoomAvatars.Store(roomID, existingBadged)
			}
			if lastRawAvatar == "" {
				lastRawAvatar = p.Avatar
			}
			if lastAvatarHash == "" {
				lastAvatarHash = p.AvatarHash
			}
		}
	}

	if u != nil {
		u.mu.RLock()
		if existingBadged == "" {
			existingBadged = u.PortalBadgedAvatars[chatID]
		}
		if lastRawAvatar == "" {
			lastRawAvatar = u.PortalAvatars[chatID]
		}
		if lastAvatarHash == "" && u.PortalAvatarHashes != nil {
			lastAvatarHash = u.PortalAvatarHashes[chatID]
		}
		u.mu.RUnlock()
	}

	cleanRaw := normalizeAvatarURL(rawURL)
	cleanLast := normalizeAvatarURL(lastRawAvatar)

	var photoBytes []byte
	var photoFetched bool

	// Skip re-uploading unchanged avatars unless force is true:
	// Saved Messages uses a static embedded icon; regular rooms compare URL first, then SHA-256 bytes.
	if !force {
		if isSaved {
			if existingBadged == "" && as != nil {
				var avatarEv event.RoomAvatarEventContent
				if errState := as.BotIntent().StateEvent(ctx, roomID, event.StateRoomAvatar, "", &avatarEv); errState == nil && avatarEv.URL != "" {
					existingBadged = string(avatarEv.URL)
					if u != nil {
						u.mu.Lock()
						if u.PortalBadgedAvatars == nil {
							u.PortalBadgedAvatars = make(map[int64]string)
						}
						u.PortalBadgedAvatars[chatID] = existingBadged
						u.mu.Unlock()
						u.SavePortal(chatID)
					}
				}
			}
			if existingBadged != "" {
				currentRoomAvatars.Store(roomID, existingBadged)
				return
			}
		} else if existingBadged != "" {
			if rawURL == "" || (lastRawAvatar != "" && cleanRaw == cleanLast) {
				currentRoomAvatars.Store(roomID, existingBadged)
				if cleanRaw != "" {
					targetID := resolveTargetUserID(u, chatID)
					urlKey := fmt.Sprintf("badge:url:%d:%s:%s", targetID, cleanRaw, title)
					badgedMXCCache.Store(urlKey, existingBadged)
				}
				return
			}

			// URL changed (e.g. rotated signed ?r= token); download and compare SHA-256 bytes.
			fetched, fetchErr := fetchAvatarBytes(ctx, rawURL)
			if fetchErr != nil {
				log.Printf("[AvatarBadge] Failed to fetch avatar URL for %s (ChatID=%d), keeping existing avatar: %v", title, chatID, fetchErr)
				return
			}
			photoBytes = fetched
			photoFetched = true
			newHash := computeAvatarHash(photoBytes)
			if lastAvatarHash != "" && newHash == lastAvatarHash {
				// Image bytes unchanged: update stored URL without sending a new m.room.avatar event.
				currentRoomAvatars.Store(roomID, existingBadged)
				targetID := resolveTargetUserID(u, chatID)
				if cleanRaw != "" {
					urlKey := fmt.Sprintf("badge:url:%d:%s:%s", targetID, cleanRaw, title)
					badgedMXCCache.Store(urlKey, existingBadged)
				}
				hashKey := fmt.Sprintf("badge:hash:%d:%s:%s", targetID, newHash, title)
				badgedMXCCache.Store(hashKey, existingBadged)
				if u != nil {
					u.mu.Lock()
					u.PortalAvatars[chatID] = rawURL
					u.mu.Unlock()
					u.SavePortal(chatID)
				}
				if globalDB != nil {
					if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil {
						p.Avatar = rawURL
						_ = globalDB.SavePortal(p)
					}
				}
				return
			}
		}
	}

	if !isSaved && !photoFetched && rawURL != "" {
		fetched, fetchErr := fetchAvatarBytes(ctx, rawURL)
		if fetchErr != nil {
			if existingBadged != "" && !force {
				log.Printf("[AvatarBadge] Failed to fetch avatar URL for %s (ChatID=%d), keeping existing avatar: %v", title, chatID, fetchErr)
				return
			}
		} else {
			photoBytes = fetched
		}
	}

	genChatID := chatID
	if isSaved {
		genChatID = 0
	}
	mxcStr, photoHashHex := getOrGenerateBadgedAvatarFromBytes(ctx, as, u, genChatID, rawURL, title, photoBytes, force)
	if mxcStr == "" {
		return
	}

	if isSaved {
		ensureRoomName(ctx, roomID, SavedMessagesTitle)
	}

	if existingBadged == mxcStr {
		currentRoomAvatars.Store(roomID, mxcStr)
		if u != nil {
			u.mu.Lock()
			if u.PortalBadgedAvatars == nil {
				u.PortalBadgedAvatars = make(map[int64]string)
			}
			if u.PortalAvatarHashes == nil {
				u.PortalAvatarHashes = make(map[int64]string)
			}
			u.PortalBadgedAvatars[chatID] = mxcStr
			if photoHashHex != "" {
				u.PortalAvatarHashes[chatID] = photoHashHex
			}
			if rawURL != "" {
				u.PortalAvatars[chatID] = rawURL
			}
			u.mu.Unlock()
			u.SavePortal(chatID)
		}
		return
	}

	// Check current Matrix room state to avoid emitting duplicate avatar events.
	var avatarEv event.RoomAvatarEventContent
	if errState := as.BotIntent().StateEvent(ctx, roomID, event.StateRoomAvatar, "", &avatarEv); errState == nil {
		if string(avatarEv.URL) == mxcStr {
			currentRoomAvatars.Store(roomID, mxcStr)
			if u != nil {
				u.mu.Lock()
				if u.PortalBadgedAvatars == nil {
					u.PortalBadgedAvatars = make(map[int64]string)
				}
				if u.PortalAvatarHashes == nil {
					u.PortalAvatarHashes = make(map[int64]string)
				}
				u.PortalBadgedAvatars[chatID] = mxcStr
				if photoHashHex != "" {
					u.PortalAvatarHashes[chatID] = photoHashHex
				}
				if rawURL != "" {
					u.PortalAvatars[chatID] = rawURL
				}
				u.mu.Unlock()
				u.SavePortal(chatID)
			}
			return
		}
	}

	oldBadgedMXC := existingBadged
	currentRoomAvatars.Store(roomID, mxcStr)
	if u != nil {
		u.mu.Lock()
		if u.PortalBadgedAvatars == nil {
			u.PortalBadgedAvatars = make(map[int64]string)
		}
		if u.PortalAvatarHashes == nil {
			u.PortalAvatarHashes = make(map[int64]string)
		}
		u.PortalBadgedAvatars[chatID] = mxcStr
		u.PortalAvatars[chatID] = rawURL
		u.PortalAvatarHashes[chatID] = photoHashHex
		u.mu.Unlock()
		u.SavePortal(chatID)
	}
	if globalDB != nil {
		if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil {
			p.BadgedAvatar = mxcStr
			p.AvatarHash = photoHashHex
			if rawURL != "" {
				p.Avatar = rawURL
			}
			_ = globalDB.SavePortal(p)
		}
	}

	var errRoom error
	_, errRoom = as.BotIntent().SendStateEvent(ctx, roomID, event.StateRoomAvatar, "", map[string]interface{}{
		"url": mxcStr,
	})
	if errRoom != nil && u != nil && u.MXID != "" {
		_, errRoom = as.Intent(u.MXID).SendStateEvent(ctx, roomID, event.StateRoomAvatar, "", map[string]interface{}{
			"url": mxcStr,
		})
	}
	if errRoom == nil {
		log.Printf("[AvatarBadge Room SUCCESS] %s (%s) -> %s", title, roomID, mxcStr)
		if !AppConfig.Sync.IsolateContacts && oldBadgedMXC != "" && oldBadgedMXC != mxcStr {
			go deleteSynapseMedia(ctx, oldBadgedMXC)
		}
	} else {
		log.Printf("[AvatarBadge Room ERROR] %s: %v", roomID, errRoom)
	}
}

// deleteSynapseMedia deletes a media item via the Synapse Admin API to clean up superseded badged avatars.
func deleteSynapseMedia(ctx context.Context, mxcURI string) {
	// mxc://server_name/media_id -> server_name, media_id
	mxcURI = strings.TrimPrefix(mxcURI, "mxc://")
	parts := strings.SplitN(mxcURI, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		log.Printf("[AvatarCleanup] Invalid MXC URI format: mxc://%s", mxcURI)
		return
	}
	serverName := parts[0]
	mediaID := parts[1]

	adminToken := getSynapseAdminToken()
	if adminToken == "" {
		log.Printf("[AvatarCleanup] No admin token available, skipping media deletion for %s", mediaID)
		return
	}

	deleteURL := fmt.Sprintf("%s/_synapse/admin/v1/media/%s/%s", resolveHomeserverURL(), serverName, mediaID)
	req, err := http.NewRequestWithContext(ctx, "DELETE", deleteURL, nil)
	if err != nil {
		log.Printf("[AvatarCleanup] Failed to create DELETE request: %v", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[AvatarCleanup] DELETE request failed for %s: %v", mediaID, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == 200 {
		log.Printf("[AvatarCleanup SUCCESS] Deleted old badged avatar mxc://%s/%s from Synapse", serverName, mediaID)
	} else {
		log.Printf("[AvatarCleanup] DELETE mxc://%s/%s returned status %d", serverName, mediaID, resp.StatusCode)
	}

	rawMXC := "mxc://" + serverName + "/" + mediaID
	badgedMXCCache.Range(func(key, val interface{}) bool {
		if valStr, ok := val.(string); ok && (valStr == rawMXC || valStr == mxcURI || valStr == "mxc://"+mxcURI) {
			badgedMXCCache.Delete(key)
		}
		return true
	})
}

