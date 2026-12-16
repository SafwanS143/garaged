// Filled in at build time by scripts/web-deploy.sh from `terraform output`
// (or web/.env.local for `npm run dev`).
export const config = {
  // Same origin: "/doors/1". CloudFront passes it to the API (infra/main/web.tf);
  // `npm run dev` proxies it (vite.config.ts).
  apiUrl: (import.meta.env.VITE_API_URL ?? "") as string,
  authDomain: (import.meta.env.VITE_AUTH_DOMAIN ?? "") as string,
  clientId: (import.meta.env.VITE_CLIENT_ID ?? "") as string,
};

/** The API without the door part, for /me and /admin. */
export const apiRoot = config.apiUrl.replace(/\/doors\/[^/]+$/, "");

export const configured = Boolean(config.apiUrl && config.authDomain && config.clientId);
