import type { CSSProperties } from "react"
import { Toaster } from "sonner"
import { useTheme } from "@/lib/theme"

// Sonner sets text colors of its own on its list, too light to read in the light theme: the console's are used instead.
// "inherit" because the names are the same.
const textColors = {
  "--success-text": "inherit",
  "--warning-text": "inherit",
  "--error-text": "var(--destructive-text)",
  "--info-text": "var(--foreground)",
} as CSSProperties

export function Toasts() {
  const { dark } = useTheme()
  return <Toaster richColors position="top-right" theme={dark ? "dark" : "light"} style={textColors} />
}
