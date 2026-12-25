# W7.3 Windows component evaluation

WinUI 3 TextBlock, Expander, TextBox, Button and ContentDialog provide
native inventory, descriptor metadata and confirmation. The system
FileOpenPicker is associated with the shell window and the upload sends
bounded chunks to the daemon. No plugin code runs in the page.

This is a composition of existing native controls (DD8 steps 1–3). It
needs no new library, custom reusable control, or WebView2. Session 0
can build and run contract tests but cannot establish Narrator, high
contrast or interactive picker acceptance.
