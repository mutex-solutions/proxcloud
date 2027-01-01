# Signing In and Activating Billing

New resources stay locked until your account is activated. Activation needs your billing details and, where your operator asks for one, a way to pay. Once that is settled your billing profile flips to active, opening up every resource type in the portal.

## Create your account

The sign-in screen has a **Register** link — use it to open an account with your email address. That email doubles as your username and is where invoices and notifications will land, so choose the address that belongs on your records. Confirm the email, and you can sign in.

The first time you sign in, ProxCloud sets up your account. If you are not in an organization yet, the start page asks you to create your organization and its first project, or, where the operator creates organizations, to wait for an invitation.

## If the console asks whether this is your account

The console remembers which account signed in last in your browser. When another one signs in, it asks: "You are now signed in as … Last time it was …"

- **It is your account**, for example because you have two, or because you share the computer: press **Continue**.
- **It is not:** press **Sign out**, then delete the cookies of the host the message names, and of the domains above it, in this browser, and sign in again. A web page below the same domain can have planted a cookie that signs you in to somebody else's account, so that they see what you enter there.

## Tell us who to bill

Open **Billing** in the sidebar; it opens on the **Funds** tab. If your billing profile is still incomplete, this tab asks for your billing details before anything else:

- First and last name
- Phone number
- Street address, city, and ZIP/postal code
- Country

Submit the form and the portal acknowledges with "Billing details saved". These values print on every invoice, so keep them aligned with your company or personal records.

## Set up a way to pay

Do either one of these:

- **Deposit funds.** Still on **Billing → Funds**, type an amount and pay by card. If your account is charged tax, it is added to what the card pays; with a new card, the dialog shows the total before you pay. The amount you typed lands in your account balance and gets drawn down by later bills.
- **Save a card.** On **Billing → Cards**, add a debit or credit card. It's verified and kept on file with our payment provider for future charges — no money moves right now.

Only **Card added** confirms that the card was saved. A pending verification is not a saved card. If a payment is pending, check **Billing → History → Account credits** before paying again.

Some operators activate accounts a different way — by manually checking your identity or business details instead. If your cloud works like that, the portal tells you what's still pending, and your account activates the moment the operator signs off.

## Confirmation

Once your billing details are saved, and a deposit or a card is on file where your operator asks for one, your billing profile goes active. From that point the full sidebar is yours: servers, volumes, networks, and everything else.

## Reading your balance

The strip at the top of **Billing** is always your source of truth for where you stand, whichever tab is open:

- **Balance** — your credit minus what your unpaid bills still ask for. It can read below zero: [How metering and billing work](/docs/concepts/billing-and-metering) says what a negative balance means.
- **Account credit** and **Promotional credit** — what you deposited or the operator granted you, and credit you redeemed with a promo code, shown under the balance. The **Funds** tab has a **Promo code** box for redeeming one.
- The **month so far**, the **month-end estimate** and **days of credit left** — what every project on the billing profile has cost this month, where the month is heading if nothing changes, and roughly how long the balance lasts at today's rate.

Older invoices and payments are filed under **Billing → History**. For the bigger picture of how those charges are calculated, see [How Metering and Billing Work](/docs/concepts/billing-and-metering).
