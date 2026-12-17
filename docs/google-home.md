# Google Home: "Hey Google, close the garage"

The garage door shows up in the Google Home app as a garage door, so any Android phone (Gemini or Google Assistant) and any Google speaker can control it:

- "Hey Google, close the garage." Closes it. No PIN.
- "Hey Google, open the garage." Opens it, or first asks for your **PIN** if you've set one.
- "Hey Google, is the garage open?" Google reads the state.

Each person can link their own account, so the activity log says who did it ("Mom, with Google"), and Restrict and Remove in Settings apply to Google at once, like everything else.

A household can instead share one person's link (Google Home app > Settings > Household > invite). Google then sends every command with that person's token, so the server can't tell who spoke. To label those commands, set `google_shown_as` (Terraform, in your local `terraform.tfvars`): every Google command then shows as "<name>, with Google" in the app and on the Pi, while the audit log still records the linked account as the actor.

## How it works

```
Google Assistant --(OAuth account link)--> Cognito managed login (passkey)
Google Assistant --POST /google/fulfillment--> API Gateway -> Lambda -> IoT Core -> Pi
```

- **Account linking** is OAuth with Cognito as the server, through its own app client (`garaged-google-home`, infra/main/google.tf). Google keeps the client secret and a refresh token per person.
- **Fulfillment** is one route, `POST /google/fulfillment`, handling Google's four intents: SYNC (the garage door, type `GARAGE`, trait `OpenClose`, open or closed only), QUERY (state from the shadow), EXECUTE (open or close through the same command path as the app: rate limit, audit, Pi rules), DISCONNECT (audited).
- The Lambda accepts **only** the Google client's tokens on that route, and refuses them on every other route. The app's tokens and voice keys don't work on the Google route.
- **PIN (optional, per person)**: set in the app (Settings > Google Home > Voice PIN). With one, Google asks for it out loud before opening, never before closing. Stored as a salted PBKDF2-SHA256 hash; five wrong PINs within 15 minutes lock opening by voice for 15 minutes. Without one, opening needs no PIN, and the app says so. That's a deliberate choice for a private integration: Google's speakers are inside the house, and a spoken PIN is heard by whoever is in the room. The case it still covers is a phone in someone else's hands, or a TV or video saying "Hey Google, open the garage". Google requires the PIN only for a published integration.
- What Google hears back: "already closed", "is busy" (moving, or just used), "isn't available" (the Pi is offline), and so on. A press that went through comes back as "under way" (the door takes ~13 s).
- Not done yet: Report State (Google asks for the state each time instead of being told when it changes). Google requires it only for certification, which this private integration doesn't need.

## Setup (once)

1. **Create the project.** Go to the [Google Home Developer Console](https://console.home.google.com), sign in with your Google account, and use **Create a project**. Note its **project ID**.

2. **Create the Cognito client.** With the project ID:

   ```bash
   cd infra/main
   aws sso login --profile garaged
   export AWS_PROFILE=garaged
   terraform apply -var google_project_id=<project-id>
   terraform output google_home              # client id, authorization/token URLs, fulfillment URL
   terraform output -raw google_client_secret
   ```

   Paste the secret straight into the console. From PowerShell use `Set-Clipboard -Value (terraform output -raw google_client_secret)`: piping to `clip` adds a line break, and a secret with one fails the link with only "Something went wrong" in the Google Home app.

   Keep `-var google_project_id=...` on every later apply (or put it in a local, untracked `terraform.tfvars`), or Terraform deletes the client.

3. **Add the integration.** In the project: **Add cloud-to-cloud integration**.
   - Device type: **Garage**.
   - **Cloud fulfillment URL**: `fulfillment_url` from step 2.
   - **Account linking** (OAuth): the client ID and secret, the **Authorization URL** and **Token URL** from step 2, scope `openid`.
   - Under **Permissions**, tick **Have Google transmit Client ID and secret via HTTP basic auth header** (Cognito's token endpoint wants Basic auth).
   - App branding needs a 144 x 144 PNG logo.

4. **Turn on testing.** In the console: **Test**, then test the integration. That makes it visible in your Google Home app while it isn't published.

5. **Link your account.** On your phone, in the **Google Home** app: **+** > **Device** > **Works with Google Home**, search for the integration (shown as `[test] ...`), and sign in with your passkey on the garage's sign-in page.

6. **Optional: set a PIN** in the garage app (Settings > Google Home > Voice PIN) if you want Google to ask before opening.

7. **Try it**: "Hey Google, is the garage open?", then "Hey Google, close the garage" with the door shut (Google says it's already closed).

### Family

An unpublished integration works only for accounts on the project. For each person:

1. In the [Google Cloud console](https://console.cloud.google.com/iam-admin/iam) for the same project, grant their Google account the **Viewer** role.
2. They open the Developer Console once, go to **Test**, and test the integration. Then it shows up in their Google Home app.
3. They link their own garage account (step 5) and, if they want, set a PIN (step 6).

## Phones, speakers and Gemini

- **Gemini on Android phones won't control garage doors by voice.** Google treats them as security devices and Gemini refuses ("I don't have any way to close your garage door"), without calling the server. On phones, use the Google Home app: a Favorites widget or the quick-settings device tile, one tap. Google speakers and the Home app work.
- **iPhones** have no "Hey Google" wake word; use the Siri shortcuts ([voice.md](voice.md)) there.

## Turning it off

- One person: Remove them in Settings (their Cognito account is disabled, so Google's next token refresh fails and the link ends), or they unlink it in the Google Home app.
- Everyone: `terraform apply` without `google_project_id`. The client and its tokens are deleted, and the route answers 404.
