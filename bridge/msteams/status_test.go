package msteams

import (
	"testing"
	"time"

	"github.com/42wim/matterircd/utils"
	"github.com/matterbridge/msteamsclient"
	"github.com/stretchr/testify/assert"
)

func TestMSTeamsOnDemandTimezoneAndStatusNote(t *testing.T) {
	mc := msteamsclient.New(msteamsclient.Credentials{})
	mc.CacheUser(&msteamsclient.User{
		MRI:      "8:orgid:alice",
		TimeZone: "America/New_York",
	})

	now := time.Date(time.Now().UTC().Year()+1, 12, 18, 2, 0, 0, 0, time.UTC) // 13:00 AEDT, 21:00 EST (Dec 17)
	expFuture := now.Add(4 * time.Hour)                                       // 17:00 AEDT, 01:00 EST

	assert.Equal(t, "America/New_York", mc.GetUserTimezone("8:orgid:alice"))
	assert.Equal(t, "21:00", utils.FormatLocalTime(mc.GetUserTimezone("8:orgid:alice"), now))

	userLoc, ok := utils.LoadLocation(mc.GetUserTimezone("8:orgid:alice"))
	assert.True(t, ok)

	formatted := utils.FormatCustomStatus("In a meeting", expFuture, "Australia/Sydney", userLoc, now)
	assert.Equal(t, "In a meeting (Until Today at 17:00, local time: 01:00)", formatted)
}
