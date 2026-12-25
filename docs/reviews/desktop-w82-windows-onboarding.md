# W8.2: WinUI onboarding

**DD8 decision:** Use a native ContentDialog with a Frame for the current
wizard page. ComboBox, PasswordBox, Buttons and a scrollable content panel meet
the form and page requirements; additional NavigationView sidebars would
expose unusable step jumps. No additional control library, custom reusable
components, isolated web views or component exceptions.

Both helpers pass the W8.1 current-user Authenticode and path checks. The
device token goes into the exact profile's DPAPI vault before profile
persistence. Service setup uses only the current-user Task Scheduler adapter;
registration failure does not roll back identity or configuration.
