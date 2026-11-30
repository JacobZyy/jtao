import { createCatppuccinPlugin } from '@catppuccin/daisyui'
import plugin from 'tailwindcss/plugin'

const CATPPUCCIN_FLAVORS = ['latte', 'frappe', 'macchiato', 'mocha']

export default plugin.withOptions(() => (api) => {
  for (const flavor of CATPPUCCIN_FLAVORS) {
    createCatppuccinPlugin(flavor)().handler(api)
  }
})
