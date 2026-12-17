# Voice: Siri and Galaxy shortcuts

Each phone gets its own voice key, and its shortcuts call the same address as the app. The API answers every request with a short `speech` sentence, so a shortcut only has to say that one field:

| You say | The shortcut sends | You hear |
| --- | --- | --- |
| "Hey Siri, close the garage" | `POST /doors/1/commands {"intent": "close"}` | "Closing the garage." / "The garage is already closed." |
| "Hey Siri, open the garage" | `POST /doors/1/commands {"intent": "open"}` | "Opening the garage." |
| "Hey Siri, is the garage open?" | `GET /doors/1/status` | "The garage is open, and has been for 25 minutes." |

For a voice key, the API sends the command to the Pi first and then waits up to 5 s for the Pi's answer, so what you hear is what the Pi actually did (usually about a second): "already closed", "the door is moving", "the garage didn't answer", and so on. The door never waits for this. Refusals are spoken too: "This phone can only close the garage.", "The garage was just used. Try again in a few seconds." Full list: [speech.go](../api/internal/api/speech.go).

## 1. Make a key for the phone

In the app: Settings > Voice and shortcuts > **Add a device**. Name it after the phone ("Dad's iPhone") and pick:

- **Open and close**: everything the app can do.
- **Close only**: for a phone whose Siri works while it's locked (see step 3). Asking it to open says "This phone can only close the garage."

The key (`gdt_...`) is shown once, with the two addresses below. Copy it straight into the shortcuts. If it's lost, revoke it and add the device again.

```
https://d2kcrt1ymeqae1.cloudfront.net/doors/1/commands   open and close
https://d2kcrt1ymeqae1.cloudfront.net/doors/1/status     is it open?
```

(The API Gateway address from `terraform output api_url` works the same way.)

## 2. iPhone: three shortcuts

In the Shortcuts app, tap **+** and build **Close the garage**:

1. Add **Get Contents of URL**. URL: the `/commands` address. Tap the arrow to show more:
   - Method: **POST**
   - Headers: add `Authorization` with the value `Bearer gdt_...` (the word Bearer, a space, then the key).
   - Request Body: **JSON**. Add a **Text** field: key `intent`, value `close`.
2. Add **Get Dictionary Value**: get **Value** for key `speech` in **Contents of URL**.
3. Add **Show Result** with the **Dictionary Value**. Siri reads it out; tapped from the home screen it shows as a banner. (**Speak Text** also works, but speaks out loud even when you tap it.)
4. Name the shortcut **Close the garage**. The name is what you say to Siri.

Duplicate it as **Open the garage** with `intent` = `open`. For **Is the garage open**, use the `/status` address with Method **GET** and no request body; the other steps are the same.

Then: "Hey Siri, close the garage."

## 3. Siri on a locked iPhone

Try "Hey Siri, open the garage" with the phone locked. Apple's guide says Siri won't run shortcuts that open apps while locked, and these don't open an app, so they may run. Users report it both ways, so check on each phone ([Apple's Shortcuts guide](https://support.apple.com/guide/shortcuts/apd07c25bb38/ios), [Apple Community thread](https://discussions.apple.com/thread/252225694)).

If it opens while locked, anyone holding the phone can open the garage by voice. Pick one:

- Make that phone's key **Close only**. Closing while locked is fine; opening needs the app (Face ID).
- Or, if the shortcut's details offer it, turn off **Allow Running When Locked** for Open the garage.
- Or turn off Settings > Siri > **Allow Siri When Locked** (affects all of Siri).

## 4. Galaxy: HTTP Shortcuts

Install [HTTP Shortcuts](https://http-shortcuts.rmy.ch/) (open source, Play Store or F-Droid). Create a **Regular Shortcut** named **Close the garage**:

- **Basic request settings**: Method **POST**, URL: the `/commands` address.
- **Request headers**: `Authorization` = `Bearer gdt_...`
- **Request body**: Custom text, content type `application/json`, body `{"intent": "close"}`
- **Response handling**: don't show the response (the script below speaks it).
- **Scripting**, Run on Success:

  ```js
  const s = JSON.parse(response.body).speech;
  showToast(s);
  speak(s);
  ```

  Run on Failure (the API's refusals are 4xx with the same `speech` field):

  ```js
  let s = "I couldn't reach the garage.";
  try { s = JSON.parse(response.body).speech || s; } catch (e) {}
  showToast(s);
  speak(s);
  ```

Make **Open the garage** the same way, and **Is the garage open** as a **GET** to `/status` with no body.

**One-tap widget** (the done-when for Galaxy): long-press the home screen > Widgets > HTTP Shortcuts, and place each shortcut.

**Voice**: there's no reliable built-in way. Gemini (the default assistant on new Galaxys) can't call a web address or run another app's shortcut, HTTP Shortcuts has no voice trigger, and Samsung has dropped Bixby Quick Commands on One UI 7 ([Samsung](https://www.samsung.com/ae/support/mobile-devices/why-is-bixby-quick-commands-not-working-and-why-have-the-feature-menus-disappeared/)). "Hey Google, open garaged" opens the installed app, then it's one tap. Real voice control on Android ("Hey Google, close the garage") needs a Google Home integration, which is planned.

## Test without a phone

```bash
KEY=gdt_...   # a key from step 1; revoke it afterwards
URL=https://d2kcrt1ymeqae1.cloudfront.net/doors/1
curl -s -H "Authorization: Bearer $KEY" "$URL/status"
# "stop" on a door that isn't moving is always a no-op: "The garage door isn't moving."
curl -s -H "Authorization: Bearer $KEY" -X POST "$URL/commands" -d '{"intent":"stop"}'
```
