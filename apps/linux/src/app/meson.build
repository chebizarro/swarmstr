app_ui = import('gnome').compile_resources('metiq-ui', '../../data/metiq.gresource.xml',
  source_dir: '../../data')
app_sources = files('controller.c', 'trust.c')
desktop_deps = [client_dep, gtk, adw]
desktop_args = []
identity_sources = []
if get_option('relay_chat').enabled()
  desktop_deps += [relay_chat_dep, dependency('libqrencode')]
  desktop_args += ['-DMETIQ_HAVE_SIGNER']
  identity_sources += files('signer-panel.c')
endif
if host_machine.system() == 'linux'
  portal = dependency('libportal', required: false)
  if portal.found()
    desktop_args += ['-DMETIQ_HAVE_PORTAL']
    desktop_deps += [portal]
  endif
endif
executable('metiq-desktop', 'main.c', app_sources, identity_sources, app_ui,
  dependencies: desktop_deps, c_args: desktop_args, install: true)
install_data('../../data/org.metiq.Desktop.desktop', install_dir: get_option('datadir') / 'applications')
install_data('../../data/org.metiq.Desktop.svg', install_dir: get_option('datadir') / 'icons/hicolor/scalable/apps')

executable('metiq-gtk-smoke', 'main.c', app_sources, app_ui,
  dependencies: [client_dep, gtk, adw], c_args: ['-DMETIQ_SMOKE'])

controller_test = executable('metiq-controller-test', '../../tests/controller.c', app_sources,
  include_directories: include_directories('.'), dependencies: client_dep)
test('GTK desktop controller', controller_test)
