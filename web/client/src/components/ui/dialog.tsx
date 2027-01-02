"use client"

import * as React from "react"
import { XIcon } from "lucide-react"
import { Dialog as DialogPrimitive } from "radix-ui"

import { cn } from "@/lib/utils"
import { DialogEdit, DialogGate, LocationContext, useLocationForm } from "@/lib/hooks"
import { Button } from "@/components/ui/button"

// What opened the dialog when there is no DialogTrigger: it gets the focus back.
const DialogOpener = React.createContext<HTMLElement | null>(null)
function focused() {
  if (typeof document === "undefined") return null // rendered to text, in tests
  const at = document.activeElement
  // An entry of a menu goes away with its menu: the button of the menu stays.
  const menu = at?.closest("[role=menu]")?.getAttribute("aria-labelledby")
  const from = menu ? document.getElementById(menu) : at
  return from instanceof HTMLElement && from !== document.body ? from : null
}

function Dialog({
  hasDraft, ...props
}: React.ComponentProps<typeof DialogPrimitive.Root> & {
  // A controlled form can restore values after Cancel. Only the owner knows when it has reset them.
  hasDraft?: boolean
}) {
  const location = React.useContext(LocationContext)
  const [edited, setEdited] = React.useState(false)
  if (!props.open && edited) setEdited(false)
  useLocationForm(!!props.open && (edited || !!hasDraft))
  // Read while rendering: an autoFocus in the dialog takes the focus before any effect runs.
  const [opened, setOpened] = React.useState(() => ({ open: !!props.open, by: props.open ? focused() : null }))
  if (opened.open !== !!props.open) setOpened({ open: !!props.open, by: props.open ? focused() : opened.by })
  return (
    <DialogOpener.Provider value={opened.by}>
      <DialogEdit.Provider value={location && props.open ? () => setEdited(true) : undefined}>
        <DialogPrimitive.Root data-slot="dialog" {...props} />
      </DialogEdit.Provider>
    </DialogOpener.Provider>
  )
}

function DialogTrigger({
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Trigger>) {
  return <DialogPrimitive.Trigger data-slot="dialog-trigger" {...props} />
}

function DialogPortal({
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Portal>) {
  return <DialogPrimitive.Portal data-slot="dialog-portal" {...props} />
}

function DialogClose({
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Close>) {
  return <DialogPrimitive.Close data-slot="dialog-close" {...props} />
}

function DialogOverlay({
  className,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Overlay>) {
  return (
    <DialogPrimitive.Overlay
      data-slot="dialog-overlay"
      className={cn(
        "fixed inset-0 z-50 bg-black/50 data-[state=closed]:animate-out data-[state=closed]:fade-out-0 data-[state=open]:animate-in data-[state=open]:fade-in-0",
        className
      )}
      {...props}
    />
  )
}

function DialogContent({
  className,
  children,
  showCloseButton = true,
  onCloseAutoFocus,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Content> & {
  showCloseButton?: boolean
}) {
  const gate = React.useContext(DialogGate)
  const opener = React.useContext(DialogOpener)
  return (
    <DialogPortal data-slot="dialog-portal">
      <DialogOverlay />
      <DialogPrimitive.Content
        data-slot="dialog-content"
        onChangeCapture={React.useContext(DialogEdit)}
        onCloseAutoFocus={(event) => {
          onCloseAutoFocus?.(event)
          if (event.defaultPrevented || !opener?.isConnected) return
          event.preventDefault()
          opener.focus()
        }}
        className={cn(
          "fixed top-[50%] left-[50%] z-50 grid w-full grid-cols-1 max-w-[calc(100%-2rem)] translate-x-[-50%] translate-y-[-50%] gap-4 rounded-lg border border-border-strong bg-popover p-6 shadow-modal duration-200 outline-none data-[state=closed]:animate-out data-[state=closed]:fade-out-0 data-[state=closed]:zoom-out-95 data-[state=open]:animate-in data-[state=open]:fade-in-0 data-[state=open]:zoom-in-95 sm:max-w-lg",
          className
        )}
        {...props}
      >
        {gate ? <><fieldset disabled={gate.shut} className="contents">{children}</fieldset>{gate.why}</> : children}
        {showCloseButton && (
          <DialogPrimitive.Close
            data-slot="dialog-close"
            className="absolute top-4 right-4 rounded-xs opacity-70 ring-offset-background transition-opacity hover:opacity-100 focus:ring-2 focus:ring-ring focus:ring-offset-2 focus:outline-hidden disabled:pointer-events-none data-[state=open]:bg-accent data-[state=open]:text-muted-foreground [&_svg]:pointer-events-none [&_svg]:shrink-0 [&_svg:not([class*='size-'])]:size-4"
          >
            <XIcon />
            <span className="sr-only">Close</span>
          </DialogPrimitive.Close>
        )}
      </DialogPrimitive.Content>
    </DialogPortal>
  )
}

function DialogHeader({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="dialog-header"
      className={cn("flex flex-col gap-2 text-center sm:text-left", className)}
      {...props}
    />
  )
}

function DialogFooter({
  className,
  showCloseButton = false,
  children,
  ...props
}: React.ComponentProps<"div"> & {
  showCloseButton?: boolean
}) {
  return (
    <div
      data-slot="dialog-footer"
      className={cn(
        "flex flex-col-reverse gap-2 sm:flex-row sm:justify-end",
        className
      )}
      {...props}
    >
      {children}
      {showCloseButton && (
        <DialogPrimitive.Close asChild>
          <Button variant="outline">Close</Button>
        </DialogPrimitive.Close>
      )}
    </div>
  )
}

function DialogTitle({
  className,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Title>) {
  return (
    <DialogPrimitive.Title
      data-slot="dialog-title"
      className={cn("font-display text-base leading-tight font-semibold", className)}
      {...props}
    />
  )
}

function DialogDescription({
  className,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Description>) {
  return (
    <DialogPrimitive.Description
      data-slot="dialog-description"
      className={cn("text-sm text-muted-foreground", className)}
      {...props}
    />
  )
}

export {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogOverlay,
  DialogPortal,
  DialogTitle,
  DialogTrigger,
}
