package api

// Spoken answers for Siri and Galaxy shortcuts. Every response carries a
// short `speech` sentence, so a shortcut needs one step to say what happened:
// "Get Dictionary Value speech" then "Show Result" (iPhone), or
// speak(JSON.parse(response.body).speech) (HTTP Shortcuts on Android).

import (
	"fmt"
	"strings"
	"time"
)

// commandSpeech says what the Pi did with a command, from its ack.
func commandSpeech(intent string, ack *Ack) string {
	if ack == nil {
		return "I sent it, but the garage didn't answer. Check the app to see if the door moved."
	}
	switch ack.Code {
	case "pressed":
		switch intent {
		case "open":
			return "Opening the garage."
		case "close":
			return "Closing the garage."
		case "stop":
			if ack.State == "OPENING" {
				return "Sending the garage door back up."
			}
			return "Stopping the garage door."
		}
		return "Pressed the garage button."
	case "noop":
		if intent == "stop" {
			return "The garage door isn't moving."
		}
		return "The garage is already " + strings.ToLower(ack.State) + "."
	case "refused":
		if strings.Contains(ack.Message, "restarted") { // whatever the door is doing (device/garaged/cloud.py)
			return "The garage just restarted. Try again in a few seconds."
		}
		switch ack.State {
		case "OPENING", "CLOSING":
			return "The garage door is moving. Try again when it stops."
		case "PARTIAL":
			return "The garage door is part-way open. Check the camera in the app before you move it."
		case "FAULT":
			return "The garage door sensors disagree. Check the camera in the app."
		case "UNKNOWN":
			return "The garage just restarted and doesn't know where the door is yet. Try again in a moment."
		}
		return "The garage button was just pressed. Try again in a few seconds."
	case "paused":
		return pausedSpeech
	case "moving":
		// The Pi's camera thinks someone just started the door (docs/v2.md).
		return "The door looks like it's moving, so I didn't press the button."
	case "no_camera":
		return "I can't see the door right now, so I didn't press the button. Use the app or the wall button."
	case "expired", "future":
		return "The garage got that too late, so it ignored it. Try again."
	}
	return "The garage couldn't do that. Check the app."
}

// pausedSpeech: after the door reversed by itself, the Pi refuses close by
// voice (Siri keys, Google). The app can still close it: it has the camera.
const pausedSpeech = "The garage door reversed on its way down, so closing it by voice is paused. Check the camera in the app, then close it there."

// statusSpeech answers "Is the garage open?".
func statusSpeech(state string, forS float64, online bool, reportAgeS float64) string {
	if !online {
		return fmt.Sprintf("I can't reach the garage right now. Its last report, %s ago, said it was %s.",
			spokenDuration(time.Duration(reportAgeS)*time.Second), stateWords(state))
	}
	since := ""
	if forS >= 60 {
		since = ", and has been for " + spokenDuration(time.Duration(forS)*time.Second)
	}
	switch state {
	case "CLOSED":
		return "The garage is closed."
	case "OPEN":
		return "The garage is open" + since + "."
	case "PARTIAL":
		return "The garage is part-way open" + since + "."
	case "OPENING", "CLOSING":
		return "The garage is " + strings.ToLower(state) + "."
	case "FAULT":
		return "The garage door sensors disagree. Check the camera in the app."
	}
	return "The garage just restarted and is still checking where the door is."
}

func stateWords(state string) string {
	switch state {
	case "PARTIAL":
		return "part-way open"
	case "FAULT":
		return "reporting a sensor problem"
	case "UNKNOWN", "":
		return "checking where the door is"
	}
	return strings.ToLower(state)
}

// spokenDuration: "less than a minute", "1 minute", "25 minutes",
// "2 hours", "1 hour and 30 minutes", "3 days". Whole words: Siri reads
// "min" as "min".
func spokenDuration(d time.Duration) string {
	m := int(d.Minutes())
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case m < 1:
		return "less than a minute"
	case m < 60:
		return unit(m, "minute")
	case m < 48*60:
		if m%60 == 0 {
			return unit(m/60, "hour")
		}
		return unit(m/60, "hour") + " and " + unit(m%60, "minute")
	}
	return unit(m/(24*60), "day")
}

// errorSpeech is the spoken version of an error code.
var errorSpeech = map[string]string{
	"unauthorized":   "This shortcut's garage key doesn't work anymore. Ask an admin for a new one.",
	"restricted":     "This phone's garage access is paused. An admin can allow it again.",
	"not_set_up":     "This account isn't set up for the garage yet.",
	"forbidden":      "This phone isn't allowed to do that.",
	"rate_limited":   "The garage was just used. Try again in a few seconds.",
	"bad_request":    "The garage didn't understand that request.",
	"no_state":       "The garage hasn't reported yet. Try again in a minute.",
	"no_door":        "There's no such garage.",
	"no_route":       "There's no such garage command.",
	"store_error":    "I couldn't reach the garage, so nothing happened. Try again in a moment.",
	"publish_failed": "I couldn't reach the garage, so nothing happened. Try again in a moment.",
	"shadow_error":   "I couldn't reach the garage. Try again in a moment.",
	"auth_error":     "I couldn't check this shortcut's key. Try again in a moment.",
}

func speechForError(code string) string {
	if s, ok := errorSpeech[code]; ok {
		return s
	}
	return "Something went wrong with the garage. Check the app."
}
