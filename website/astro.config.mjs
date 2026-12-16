import { defineConfig } from 'astro/config';
import tailwindcss from '@tailwindcss/vite';

export default defineConfig({
  site: 'https://www.aurumsquared.com',
  base: '/uclip/',
  devToolbar: { enabled: false },
  vite: { plugins: [tailwindcss()] },
});
