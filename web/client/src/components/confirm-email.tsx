import { useLocation } from "react-router-dom"
import { Button } from "@/components/ui/button"
import { useAuth } from "@/lib/auth"
import { safeReturnPath } from "@/lib/signin"

// A sign-in that asks Keycloak for its "verify email" action: Keycloak shows its page, sends the mail, and its link
// comes back here with a token that says the address is proven. Somebody who opened the link in another browser
// presses it again and comes straight back.
export function ConfirmEmailButton() {
  const auth = useAuth()
  const { pathname, search } = useLocation()
  return (
    <Button
      className="w-full"
      onClick={() =>
        void auth.signinRedirect({
          extraQueryParams: { kc_action: "VERIFY_EMAIL" },
          state: { returnTo: safeReturnPath(pathname + search) },
        })
      }
    >
      Confirm email address
    </Button>
  )
}
