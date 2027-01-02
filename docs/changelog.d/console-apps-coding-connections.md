### Fixed

- While the offered apps or the locations of a project cannot be read, the customer console keeps the page open instead of showing it blank and repeating the request without end. Apps says that it could not be loaded and has a Retry button, and a page that is still loading shows a placeholder.
- The form of an app takes the first click after typing in its last field, its size and disk fields no longer overlap on small laptops, and an app that needs no DNS record shows no card for records.
- Dialogs for deleting or changing an app, starting a coding task and deleting a model key stay open until the request has ended, so a failure is always shown. A finished install or delete no longer takes you away from another page.
- Closing a dialog gives the keyboard focus back to the button that opened it, everywhere in the customer console.
- A coding task no longer asks for a model key while the keys are loading or could not be read, and marks a model name that is not valid.
- Connecting to a network in another project says what is wrong with an ID. Create network can be sent with Enter and keeps a refusal in the dialog.
- The copy button no longer covers the end of long values, such as DNS records.
- A refused model key no longer starts with the name of an API field.
