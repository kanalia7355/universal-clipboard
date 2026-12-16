import { defineConfig, triggers } from 'cf/config';

const zone = 'aurumsquared.com';
const basePath = '/uclip';
const route = 'www.' + zone + basePath;

export default defineConfig({
  worker: {
    name: 'uclip-website',
    compatibilityDate: '2026-12-10',
    assets: { basePath },
    workersDev: false,
    previewUrls: false,
    triggers: [
      triggers.fetch({ pattern: route, zone }),
      triggers.fetch({ pattern: route + '/*', zone }),
    ],
  },
});
