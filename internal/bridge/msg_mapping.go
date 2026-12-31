package bridge

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"maunium.net/go/mautrix/id"
)

var (
	eventToMaxMsgID     sync.Map // id.EventID -> int64
	maxMsgIDToEventID   sync.Map // int64 -> id.EventID
	eventToRoomID       sync.Map // id.EventID -> id.RoomID
	roomMaxMsgToEventID sync.Map // string(roomID_maxMsgID) -> id.EventID
	cidToEventID        sync.Map // int64 (cid) -> id.EventID
)

func loadMsgMappings() {
	// One-time migration from legacy msg_map.json into the database.
	mapPath := getDataFilePath("msg_map.json")
	data, err := os.ReadFile(mapPath)
	if err == nil && len(data) > 0 {
		var storage struct {
			MaxToEvent map[string]string `json:"max_to_event"`
			EventToMax map[string]int64  `json:"event_to_max"`
		}
		if err := json.Unmarshal(data, &storage); err == nil && len(storage.MaxToEvent) > 0 {
			migrated := 0
			for k, v := range storage.MaxToEvent {
				maxMsgID := parseMaxInt64(k)
				if maxMsgID != 0 && v != "" {
					evtID := id.EventID(v)
					maxMsgIDToEventID.Store(maxMsgID, evtID)
					eventToMaxMsgID.Store(evtID, maxMsgID)
					if globalDB != nil {
						_ = globalDB.SaveMessageMapping(maxMsgID, "", evtID, 0, "")
						migrated++
					}
				}
			}
			log.Printf("[Msg Map] Loaded %d mappings from %s and migrated to DB (%d saved)", len(storage.MaxToEvent), mapPath, migrated)
			_ = os.Rename(mapPath, mapPath+".bak")
			return
		}
	}
}

func registerOutgoingCID(cid int64, evtID id.EventID) {
	if cid == 0 {
		return
	}
	sentCIDs.Store(cid, true)
	if evtID != "" {
		cidToEventID.Store(cid, evtID)
	}
}

func rollbackOutgoingCID(cid int64) {
	if cid == 0 {
		return
	}
	sentCIDs.Delete(cid)
	cidToEventID.Delete(cid)
}

func storeMsgIDMapping(evtID id.EventID, maxMsgID int64, roomID ...id.RoomID) {
	if evtID != "" && maxMsgID != 0 {
		eventToMaxMsgID.Store(evtID, maxMsgID)
		maxMsgIDToEventID.Store(maxMsgID, evtID)
		var rID id.RoomID
		if len(roomID) > 0 && roomID[0] != "" {
			rID = roomID[0]
			eventToRoomID.Store(evtID, rID)
			roomMaxMsgToEventID.Store(fmt.Sprintf("%s_%d", rID, maxMsgID), evtID)
		}
		if db := globalDB; db != nil {
			if AppConfig.Sync.CatchupLimit > 0 && rID != "" {
				if err := db.SaveMessageMapping(maxMsgID, rID, evtID, 0, ""); err != nil {
					log.Print("[Catchup] Failed to save message mapping")
				}
			} else {
				go db.SaveMessageMapping(maxMsgID, rID, evtID, 0, "")
			}
		}
	}
}

func clearRoomMsgMappings(roomID id.RoomID) {
	if roomID == "" {
		return
	}
	prefix := string(roomID) + "_"
	roomMaxMsgToEventID.Range(func(key, value interface{}) bool {
		if kStr, ok := key.(string); ok && strings.HasPrefix(kStr, prefix) {
			roomMaxMsgToEventID.Delete(kStr)
		}
		return true
	})
	processedMsgIDs.Range(func(kStr string, _ bool) bool {
		if strings.HasPrefix(kStr, prefix) {
			processedMsgIDs.Delete(kStr)
		}
		return true
	})
	eventToRoomID.Range(func(key, value interface{}) bool {
		if rID, ok := value.(id.RoomID); ok && rID == roomID {
			if evtID, ok := key.(id.EventID); ok {
				if maxIDVal, ok := eventToMaxMsgID.Load(evtID); ok {
					if maxID, ok := maxIDVal.(int64); ok {
						maxMsgIDToEventID.Delete(maxID)
					}
				}
				eventToMaxMsgID.Delete(evtID)
				eventToRoomID.Delete(key)
			}
		}
		return true
	})
}

func getMaxMsgIDForEventID(evtID id.EventID) int64 {
	if evtID == "" {
		return 0
	}
	if v, ok := eventToMaxMsgID.Load(evtID); ok {
		if idVal, ok := v.(int64); ok && idVal != 0 {
			return idVal
		}
	}
	if globalDB != nil {
		if maxID, err := globalDB.GetMaxMsgIDForEventID(evtID); err == nil && maxID != 0 {
			eventToMaxMsgID.Store(evtID, maxID)
			maxMsgIDToEventID.Store(maxID, evtID)
			return maxID
		}
	}
	return 0
}

func getEventIDForMaxMsgID(maxMsgID int64, roomID ...id.RoomID) id.EventID {
	if maxMsgID == 0 {
		return ""
	}
	var rID id.RoomID
	if len(roomID) > 0 && roomID[0] != "" {
		rID = roomID[0]
		if v, ok := roomMaxMsgToEventID.Load(fmt.Sprintf("%s_%d", rID, maxMsgID)); ok {
			if evtID, ok := v.(id.EventID); ok && evtID != "" {
				return evtID
			}
		}
		if globalDB != nil {
			if evtID, err := globalDB.GetEventIDForMaxMsgID(maxMsgID, rID); err == nil && evtID != "" {
				roomMaxMsgToEventID.Store(fmt.Sprintf("%s_%d", rID, maxMsgID), evtID)
				return evtID
			}
		}
		return ""
	}
	if v, ok := maxMsgIDToEventID.Load(maxMsgID); ok {
		if evtID, ok := v.(id.EventID); ok && evtID != "" {
			return evtID
		}
	}
	if globalDB != nil {
		if evtID, err := globalDB.GetEventIDForMaxMsgID(maxMsgID, ""); err == nil && evtID != "" {
			maxMsgIDToEventID.Store(maxMsgID, evtID)
			return evtID
		}
	}
	return ""
}

func getRoomIDForMaxMsgID(maxMsgID int64) id.RoomID {
	if maxMsgID == 0 {
		return ""
	}
	if globalDB != nil {
		if rID, err := globalDB.GetRoomIDForMaxMsgID(maxMsgID); err == nil && rID != "" {
			return rID
		}
	}
	return ""
}
