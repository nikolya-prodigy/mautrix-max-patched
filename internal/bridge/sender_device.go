package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/signatures"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const senderDeviceID id.DeviceID = "MAX_SENDER_1"
const senderRecovery id.Secret = "mautrix.max.sender.signing.v1"

var senderDeviceLocks sync.Map
var signedDevices = cache.NewTTLCache[id.UserID, *senderDevice](128, time.Hour)

type senderDevice struct {
	machine    *crypto.OlmMachine
	recipients map[id.RoomID]recipientSnapshot
}
type recipientKey struct {
	identity id.Curve25519
	signing  id.Ed25519
	trust    id.TrustState
}
type recipientSnapshot struct {
	owner   id.UserID
	devices map[id.DeviceID]recipientKey
}

func (cfg EncryptionConfig) signedRoom(room id.RoomID, owner id.UserID) bool {
	return room != "" && owner != "" && cfg.Require && (cfg.SignedSenderDMs || cfg.SignedSenderRoom == string(room)) && cfg.SignedSenderOwner == string(owner)
}

func (cfg EncryptionConfig) signedGroupsFor(owner id.UserID) bool {
	return cfg.Require && cfg.SignedSenderGroups && owner != "" && cfg.SignedSenderOwner == string(owner)
}

// Profile bindings never grant permission in another room, even when a
// contact shares one Matrix identity across several portals and owners.
func (cfg EncryptionConfig) signedContact(room id.RoomID, owner, ghost id.UserID) bool {
	p, ok := senderProfiles.Load(portalSender{room, ghost})
	if !ok || room == "" || p.owner != owner {
		return false
	}
	if p.direct {
		return cfg.signedRoom(room, owner)
	}
	return cfg.signedGroupsFor(owner)
}

func prepareSender(ctx context.Context, room id.RoomID, owner, ghost id.UserID) error {
	unlock := acquireKeyedMutex(&senderDeviceLocks, string(ghost))
	defer unlock()
	if actual, err := requiredRoomRecipient(ctx, room); err != nil || actual != owner || !as.StateStore.IsInRoom(ctx, room, ghost) {
		return errors.New("room membership not ready")
	}
	_, err := loadSender(ctx, room, owner, ghost)
	return err
}

func encryptAsSender(ctx context.Context, room id.RoomID, owner, ghost id.UserID, typ event.Type, content any) (*event.EncryptedEventContent, error) {
	unlock := acquireKeyedMutex(&senderDeviceLocks, string(ghost))
	defer unlock()
	d, err := loadSender(ctx, room, owner, ghost)
	if err != nil {
		return nil, err
	}
	return d.encrypt(ctx, room, owner, typ, content)
}

func linkedSenderDM(ctx context.Context, room id.RoomID, owner id.UserID) bool {
	var linked bool
	return globalDB != nil && globalDB.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM portals
 WHERE receiver_mxid=$1 AND room_id=$2 AND chat_type='DIALOG' AND chat_id>0 AND NOT ignored)`, owner, room).Scan(&linked) == nil && linked
}

// A relay over the group limit is sent by the bot. Its outbound session
// must also be shared only with the owner, not the virtual participants.
func (cfg EncryptionConfig) ownerOnlyPortal(ctx context.Context, room id.RoomID, owner id.UserID) (bool, error) {
	dm, group := cfg.signedRoom(room, owner), cfg.signedGroupsFor(owner)
	if !dm && !group {
		return false, nil
	}
	if globalDB == nil {
		return false, errors.New("missing portal store")
	}
	var linked bool
	err := globalDB.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM portals
 WHERE receiver_mxid=$1 AND room_id=$2 AND NOT ignored AND
 (($3 AND chat_type='DIALOG' AND chat_id>0) OR ($4 AND chat_type IN ('GROUP','CHAT') AND chat_id<0)))`, owner, room, dm, group).Scan(&linked)
	return linked, err
}

func loadSender(ctx context.Context, room id.RoomID, owner, ghost id.UserID) (*senderDevice, error) {
	if !AppConfig.Sync.EncryptedGhosts || !AppConfig.Bridge.Encryption.signedContact(room, owner, ghost) || ghost.Homeserver() != as.HomeserverDomain || parseGhostTargetID(ghost) <= 0 || cryptoHelper == nil {
		return nil, errors.New("invalid signed sender scope")
	}
	p, ok := senderProfiles.Load(portalSender{room, ghost})
	if !ok || p.owner != owner {
		return nil, errors.New("missing sender binding")
	}
	if p.direct {
		if !linkedSenderDM(ctx, room, owner) {
			return nil, errors.New("no linked DM for sender")
		}
	} else if !linkedGroupSender(ctx, room, owner, ghost) {
		return nil, errors.New("no approved group sender")
	}
	return senderDeviceFor(ctx, ghost)
}

// Recheck the persistent approval even on a cache hit. Neither this query
// nor preparation may allocate a group slot or create a Matrix user.
func linkedGroupSender(ctx context.Context, room id.RoomID, owner, ghost id.UserID) bool {
	limit := AppConfig.Sync.GroupSenderLimit
	uid := parseGhostTargetID(ghost)
	if globalDB == nil || as == nil || limit == nil || !AppConfig.Bridge.Encryption.signedGroupsFor(owner) || uid <= 0 || uid == MaxSystemBotUserID || getGhostMXID(uid) != ghost {
		return false
	}
	var viewer, cid int64
	err := globalDB.db.QueryRowContext(ctx, `SELECT u.max_viewer_id,p.chat_id FROM portals p
 JOIN users u ON u.mxid=p.receiver_mxid
 JOIN max_group_senders s ON s.receiver_mxid=p.receiver_mxid AND s.chat_id=p.chat_id
 JOIN max_ghost_refs r ON r.receiver_mxid=p.receiver_mxid AND r.chat_id=p.chat_id AND r.room_id=p.room_id AND r.user_id=s.user_id AND r.kind='join'
 WHERE p.receiver_mxid=$1 AND p.room_id=$2 AND s.user_id=$3 AND p.chat_id<0
 AND p.chat_type IN ('GROUP','CHAT') AND NOT p.ignored AND u.is_authed`, owner, room, uid).Scan(&viewer, &cid)
	if err != nil || viewer <= 0 || viewer == uid {
		return false
	}
	n, err := groupLimit(ctx, globalDB.db, owner, viewer, cid, *limit)
	return err == nil && n != 0
}

// Called only after checking the unique human recipient and current joined
// membership. Loading a device must not seed the live sender profile cache.
func prepareJoinedGroupDevice(ctx context.Context, room id.RoomID, owner, ghost id.UserID) error {
	unlock := acquireKeyedMutex(&senderDeviceLocks, string(ghost))
	defer unlock()
	if cryptoHelper == nil || !AppConfig.Sync.EncryptedGhosts || !linkedGroupSender(ctx, room, owner, ghost) || !as.StateStore.IsInRoom(ctx, room, ghost) {
		return errors.New("group sender not ready")
	}
	_, err := senderDeviceFor(ctx, ghost)
	return err
}

// Caller holds the lock for this Matrix identity. Devices are per account,
// while outbound sessions and recipient snapshots are per room.
func senderDeviceFor(ctx context.Context, ghost id.UserID) (*senderDevice, error) {
	d, ok := signedDevices.Load(ghost)
	if !ok {
		bot := cryptoHelper.Machine()
		base, ok := bot.CryptoStore.(*crypto.SQLCryptoStore)
		if !ok {
			return nil, errors.New("missing persistent crypto store")
		}
		// Never change the device on the shared intent used by other rooms.
		cli := as.NewMautrixClient(ghost)
		cli.DefaultHTTPRetries = 0
		cli.Log = zerolog.Nop()
		var err error
		d, err = openSenderDevice(ctx, cli, base, bot.StateStore, AppConfig.Bridge.Encryption.ParseMinTrustState())
		if err != nil {
			return nil, err
		}
		signedDevices.Store(ghost, d)
	}
	return d, nil
}

func openSenderDevice(ctx context.Context, cli *mautrix.Client, base *crypto.SQLCryptoStore, state crypto.StateStore, minTrust id.TrustState) (*senderDevice, error) {
	uid := cli.UserID
	store := crypto.NewSQLCryptoStore(base.DB, dbutil.ZeroLogger(zerolog.Nop()), "max-sender:"+string(uid), senderDeviceID, base.PickleKey)
	// Inspect public keys before any write. Never replace an existing identity
	// on losing the local database, or take ownership of someone else's device.
	query := func() (*mautrix.RespQueryKeys, error) {
		return cli.QueryKeys(ctx, &mautrix.ReqQueryKeys{DeviceKeys: mautrix.DeviceKeysRequest{uid: mautrix.DeviceIDList{}}})
	}
	keys, err := query()
	if err != nil || keys == nil || len(keys.Failures) > 0 {
		return nil, errors.New("sender key lookup failed")
	}
	saved, err := store.GetAccount(ctx)
	if err != nil {
		return nil, errors.New("sender account unavailable")
	}
	remote, hasRemote := keys.DeviceKeys[uid][senderDeviceID]
	master, hasMaster := keys.MasterKeys[uid]
	self, hasSelf := keys.SelfSigningKeys[uid]
	if (saved == nil && (hasMaster || hasSelf || len(keys.DeviceKeys[uid]) != 0)) || hasMaster != hasSelf || (saved != nil && saved.Shared && !hasRemote) {
		return nil, errors.New("sender identity conflict")
	}
	if hasRemote && (remote.Keys.GetEd25519(senderDeviceID) != saved.SigningKey() || remote.Keys.GetCurve25519(senderDeviceID) != saved.IdentityKey()) {
		return nil, errors.New("sender device key mismatch")
	}
	cli.DeviceID = senderDeviceID
	if !hasRemote {
		if err = cli.CreateDeviceMSC4190(ctx, senderDeviceID, "MAX Bridge"); err != nil {
			return nil, errors.New("sender device creation failed")
		}
	}
	cli.SetAppServiceDeviceID = true
	machine := crypto.NewOlmMachine(cli, nil, store, state)
	machine.SendKeysMinTrust = minTrust
	machine.AllowKeyShare = func(context.Context, *id.Device, event.RequestedKeyInfo) *crypto.KeyShareRejection {
		return &crypto.KeyShareRejectNoResponse
	}
	if err = machine.Load(ctx); err != nil {
		return nil, errors.New("sender load failed")
	}
	account := machine.GetAccount()
	if !account.Shared {
		if err = store.PutAccount(ctx, account); err != nil {
			return nil, errors.New("sender account save failed")
		}
		if err = machine.ShareKeys(ctx, 0); err != nil {
			return nil, errors.New("sender device upload failed")
		}
	}
	// Persist the signing material with mautrix's encrypted secret store before
	// publishing the first identity. A restart can then resume a partial setup.
	raw, err := store.GetSecret(ctx, senderRecovery)
	if err != nil {
		return nil, errors.New("sender signing store failed")
	}
	if raw == "" {
		if hasMaster {
			return nil, errors.New("sender signing identity unavailable")
		}
		signing, err := machine.GenerateCrossSigningKeys()
		if err != nil {
			return nil, errors.New("sender signing key generation failed")
		}
		machine.CrossSigningKeys = signing
		data, err := json.Marshal(machine.ExportCrossSigningKeys())
		if err != nil || store.PutSecret(ctx, senderRecovery, string(data)) != nil {
			return nil, errors.New("sender signing key save failed")
		}
	} else {
		var seeds crypto.CrossSigningSeeds
		if json.Unmarshal([]byte(raw), &seeds) != nil || machine.ImportCrossSigningKeys(seeds) != nil {
			return nil, errors.New("sender signing key load failed")
		}
	}
	pub := machine.CrossSigningKeys.PublicKeys()
	if hasMaster {
		if master.Keys[id.NewKeyID(id.KeyAlgorithmEd25519, pub.MasterKey.String())] != pub.MasterKey || self.Keys[id.NewKeyID(id.KeyAlgorithmEd25519, pub.SelfSigningKey.String())] != pub.SelfSigningKey {
			return nil, errors.New("sender signing key mismatch")
		}
	} else if err = machine.PublishCrossSigningKeys(ctx, machine.CrossSigningKeys, nil); err != nil {
		return nil, errors.New("sender signing upload failed")
	}
	valid := func(k *mautrix.RespQueryKeys) bool {
		d := k.DeviceKeys[uid][senderDeviceID]
		if d.UserID != uid || d.DeviceID != senderDeviceID || d.Keys.GetEd25519(senderDeviceID) != account.SigningKey() || d.Keys.GetCurve25519(senderDeviceID) != account.IdentityKey() {
			return false
		}
		ok, err := signatures.VerifySignatureJSON(d, uid, pub.SelfSigningKey.String(), pub.SelfSigningKey)
		return ok && err == nil
	}
	if !valid(keys) {
		if err = machine.SignOwnDevice(ctx, machine.OwnIdentity()); err != nil {
			return nil, errors.New("sender device signing failed")
		}
		keys, err = query()
		if err != nil || keys == nil || !valid(keys) {
			return nil, errors.New("sender device signature not confirmed")
		}
	}
	return &senderDevice{machine: machine, recipients: make(map[id.RoomID]recipientSnapshot)}, nil
}

// A ghost may belong to more than one user's room. Share only with the
// validated human recipient, and rotate on restart or any device change.
func (d *senderDevice) encrypt(ctx context.Context, room id.RoomID, owner id.UserID, typ event.Type, content any) (*event.EncryptedEventContent, error) {
	m := d.machine
	devices, err := m.FetchKeys(ctx, []id.UserID{owner}, true)
	if err != nil || len(devices[owner]) == 0 {
		return nil, errors.New("no recipient devices")
	}
	current := recipientSnapshot{owner: owner, devices: make(map[id.DeviceID]recipientKey)}
	for key, dev := range devices[owner] {
		current.devices[key] = recipientKey{dev.IdentityKey, dev.SigningKey, dev.Trust}
	}
	prev := d.recipients[room]
	if prev.owner != owner || !maps.Equal(prev.devices, current.devices) {
		if err = m.CryptoStore.RemoveOutboundGroupSession(ctx, room); err != nil {
			return nil, errors.New("sender session rotation failed")
		}
		d.recipients[room] = current
	}
	return encryptForOwner(ctx, m, room, owner, typ, content)
}

func encryptForOwner(ctx context.Context, m *crypto.OlmMachine, room id.RoomID, owner id.UserID, typ event.Type, content any) (*event.EncryptedEventContent, error) {
	enc, err := m.EncryptMegolmEvent(ctx, room, typ, content)
	if crypto.IsShareError(err) {
		if err = m.ShareGroupSession(ctx, room, []id.UserID{owner}); err != nil {
			return nil, fmt.Errorf("sender session share failed (%T)", err)
		}
		enc, err = m.EncryptMegolmEvent(ctx, room, typ, content)
	}
	if err != nil {
		return nil, errors.New("sender encryption failed")
	}
	return enc, nil
}
