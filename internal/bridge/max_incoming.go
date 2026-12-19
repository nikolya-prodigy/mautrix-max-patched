package bridge

import (
	"context"
	"fmt"
	"log"

	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// handleIncomingMAXLocation bridges a MAX geolocation attachment into a Matrix m.location event.
func handleIncomingMAXLocation(ctx context.Context, roomID id.RoomID, lat, lon float64, msgID int64, intent *appservice.IntentAPI, ts int64) {
	geoURI := fmt.Sprintf("geo:%.6f,%.6f", lat, lon)
	content := map[string]interface{}{
		"msgtype": "m.location",
		"body":    fmt.Sprintf("Location: %.6f, %.6f", lat, lon),
		"geo_uri": geoURI,
		"org.matrix.msc3488.location": map[string]interface{}{
			"uri": geoURI,
		},
		relayedMarkerKey: true,
	}
	resp, err := sendEventWithRelayedMarker(ctx, intent, roomID, event.EventMessage, content, ts)
	if err != nil {
		log.Printf("[MAX -> Matrix Location ERROR] %v", err)
	} else if resp != nil {
		selfRelayedEventIDs.Store(resp.EventID, true)
		if msgID != 0 {
			storeMsgIDMapping(resp.EventID, msgID, roomID)
		}
		log.Printf("[MAX -> Matrix Location SUCCESS] Sent location to room %s (EventID=%s)", roomID, resp.EventID)
	}
}
