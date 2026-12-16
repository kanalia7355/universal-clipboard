# UClip website

Run `npm ci` and `npm run dev` from this directory. Open [localhost:4321/uclip/](http://localhost:4321/uclip/).

## Deploy

Sign in to the Aurum Squared Cloudflare account with `npx cf login`. Run `npm run deploy` to build the site and publish it to the `uclip-website` Worker.

The company site redirects [aurumsquared.com/uclip](https://aurumsquared.com/uclip) to the `www` host. Keep the Worker routes limited to `www.aurumsquared.com/uclip` and `www.aurumsquared.com/uclip/*`. The landing page owns both domains.

Cloudflare includes the query string when matching Worker routes. A separate Single Redirect in the zone handles links like `/uclip?ref=github`. It matches `www.aurumsquared.com` with path `/uclip` and a nonempty query, then sends a 307 to `https://www.aurumsquared.com/uclip/` with the query preserved. Worker deployments leave this rule alone.
