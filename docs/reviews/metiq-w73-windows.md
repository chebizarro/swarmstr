# W7.3 Windows component evaluation

WinUI 3 TextBlock, Expander, TextBox, Button and ContentDialog provide
native inventory, descriptor metadata and confirmation. The system
FileOpenPicker is associated with the shell window and the upload sends
bounded chunks to the daemon. No plugin code runs in the page.

This is a composition of existing native controls (DD8 steps 1–3). It
needs no new library, custom reusable control, or WebView2. Session 0
can build and run contract tests but cannot establish Narrator, high
contrast or interactive picker acceptance.

## Board-scoped native descriptors

The Boards view composes WinUI StackPanel, TextBlock, Button and ContentDialog. It renders the
installed descriptor description and binding result as plain native text, with
one button per daemon-declared action. An action needs both a granted instance
ticket and the operator write scope. The confirmation lists the concrete
capabilities before calling the existing board grant RPC, which requires
approval scope. A board.changed invalidation reloads the selected board.

This is a composition of toolkit controls (DD8 steps 1–3). No maintained
third-party widget, new reusable component, or isolated web view is needed;
plugin code, frame URLs and gateway credentials do not enter the card.
