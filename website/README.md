# UClip website

Run `npm ci` and `npm run dev` from this directory. Open [localhost:4321/uclip/](http://localhost:4321/uclip/).

## Deploy

Every push to `main`, including a merged pull request, runs [Deploy website](../.github/workflows/website.yml). GitHub Actions builds the pushed commit and deploys it to the `uclip-website` Worker. Deployments queue so that only one runs at a time.

The `uclip-website` GitHub environment allows deployments from the `main` branch only. It supplies the `CLOUDFLARE_ACCOUNT_ID` variable and the `CLOUDFLARE_API_TOKEN` secret to the deploy step.

For a manual deployment, sign in to the Aurum Squared Cloudflare account with `npx cf login` and run `npm run deploy` from this directory.

The company site redirects [aurumsquared.com/uclip](https://aurumsquared.com/uclip) to the `www` host. Keep the Worker routes limited to `www.aurumsquared.com/uclip` and `www.aurumsquared.com/uclip/*`. The landing page owns both domains.

Cloudflare includes the query string when matching Worker routes. A separate Single Redirect in the zone handles links like `/uclip?ref=github`. It matches `www.aurumsquared.com` with path `/uclip` and a nonempty query, then sends a 307 to `https://www.aurumsquared.com/uclip/` with the query preserved. Worker deployments leave this rule alone.
