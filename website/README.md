# UClip website

Run `npm ci` and `npm run dev` from this directory. Open [localhost:4321/uclip/](http://localhost:4321/uclip/).

## Deploy

Every push to `main`, including a merged pull request, runs [Deploy website](../.github/workflows/website.yml). The build job uploads the static files in `website/dist`. A fresh runner checks out only `website/deploy`, installs its locked Cloudflare CLI with install scripts disabled, and downloads those files.

The `uclip-website` GitHub environment allows deployments from the `main` branch only. It supplies the `CLOUDFLARE_ACCOUNT_ID` variable and the `CLOUDFLARE_API_TOKEN` secret to the deploy step.

Deployments queue one at a time. Just before publishing, the workflow skips any revision that is no longer the tip of `main`. To roll back, revert the unwanted change on `main` through a pull request. The revert follows the same queue. To retry a failed deployment, rerun the workflow for the current tip of `main`.

The company site redirects [aurumsquared.com/uclip](https://aurumsquared.com/uclip) to the `www` host. Keep the Worker routes limited to `www.aurumsquared.com/uclip` and `www.aurumsquared.com/uclip/*`. The landing page owns both domains.

Cloudflare includes the query string when matching Worker routes. A separate Single Redirect in the zone handles links like `/uclip?ref=github`. It matches `www.aurumsquared.com` with path `/uclip` and a nonempty query, then sends a 307 to `https://www.aurumsquared.com/uclip/` with the query preserved. Worker deployments leave this rule alone.
