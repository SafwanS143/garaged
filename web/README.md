# web

The PWA: Preact + TypeScript, built with Vite. Design: [garaged PWA design](https://claude.ai/artifact/UQBKpa6YkgXeY5QeRv7P1z).

- **Home:** live video from the garage (or the latest photo), the door state, and one big button that follows the door: Open / Stop while opening / Close / Reverse while closing (this opener reverses on a press while closing) / "Press the button" behind a confirmation when part-way. Disabled while the garage is offline. Status is polled every 1.5 s while the door moves and every 5 s otherwise, never while the app is in the background.
- **Activity:** door state changes (wall button and remotes included), camera checks and cats, by day.
- **Settings:** your account, passkey, door and cat alerts, home access and Google Home; for admins, alert times, device health, voice keys and people with Restrict / Allow, Revoke and Remove.

How it looks, in [src/styles.css](src/styles.css): each colour has one job (teal can be pressed, amber is an open door, blue is on its way, coral is wrong; a closed door has none), and everything is lit from above, so a button has a lip it sinks into when pressed. The main button stays down until the garage answers. The door is drawn, not an icon ([src/components/Door.tsx](src/components/Door.tsx)): it moves at the real door's measured speed, and on Activity the line is amber for as long as the door was open.

On the iPhone home screen, iOS 26 and later blur the top of an installed app. `.under-clock` in the styles, and not asking for the `black-translucent` status bar, are what stop it; iOS reads that status bar setting only when the app is added to the home screen.

The door rules the screens follow are in [src/logic.ts](src/logic.ts), with tests in `logic.test.ts`.

## Sign-in

Cognito managed login with the authorization-code flow and PKCE ([src/auth.ts](src/auth.ts)); no client secret in the app. First sign-in: the email and temporary password from the invite, then a new password, then "Add a passkey" (managed login's `/passkeys/add`). After that, Face ID or a fingerprint.

## Run and deploy

```bash
npm ci
npm test                 # logic tests
npm run e2e              # the built app in a browser, against a fake garage (docs/testing.md)
API_ORIGIN=https://<id>.execute-api.ca-central-1.amazonaws.com npm run dev
                         # plus web/.env.local: VITE_API_URL=/doors/1, VITE_AUTH_DOMAIN, VITE_CLIENT_ID
scripts/web-deploy.sh    # from the repo root: builds with `terraform output` values, uploads to S3, clears CloudFront
```

`npm run build` also renders the icons (public/apple-touch-icon.png, icon-192/512, maskable) from public/icon.svg.

The site is served by CloudFront from a private bucket ([infra/main/web.tf](../infra/main/web.tf)) with a strict Content-Security-Policy: the page may only connect to its own origin and managed login, with no third-party scripts, styles or fonts (Archivo is bundled). The API is reached through the same CloudFront origin, so there's no CORS.
