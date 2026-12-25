app_ui = import('gnome').compile_resources('metiq-ui', '../../data/metiq.gresource.xml',
  source_dir: '../../data')
app_sources = files('controller.c', 'trust.c')
workspace_sources = files('workspace.c', 'contexts.c')
desktop_deps = [client_dep, gtk, adw]
desktop_args = []
identity_sources = []
desktop_links = []
desktop_includes = []
if get_option('relay_chat').enabled()
  # The signer shares the adapter with provisional relay chat; no chat UI is enabled.
  panels_dep = subproject('grotto-panels').get_variable('panels_dep')
  desktop_links += [relay_chat]
  desktop_includes += [include_directories('../relaychat')]
  desktop_deps += chat_deps + [dependency('libqrencode'), panels_dep]
  desktop_args += ['-DMETIQ_HAVE_SIGNER']
  identity_sources += files('signer-panel.c', 'signer-identity.c')
endif
if host_machine.system() == 'linux'
  portal = dependency('libportal', required: false)
  if portal.found()
    desktop_args += ['-DMETIQ_HAVE_PORTAL']
    desktop_deps += [portal]
  endif
endif
desktop_app = executable('metiq-desktop', 'main.c', workspace_sources, app_sources, identity_sources, app_ui,
  dependencies: desktop_deps, link_whole: desktop_links, include_directories: desktop_includes,
  c_args: desktop_args, install: true)
install_data('../../data/org.metiq.Desktop.desktop', install_dir: get_option('datadir') / 'applications')
install_data('../../data/org.metiq.Desktop.svg', install_dir: get_option('datadir') / 'icons/hicolor/scalable/apps')

executable('metiq-gtk-smoke', 'main.c', workspace_sources, app_sources, app_ui,
  dependencies: [client_dep, gtk, adw], c_args: ['-DMETIQ_SMOKE'])

controller_test = executable('metiq-controller-test', '../../tests/controller.c', app_sources,
  include_directories: include_directories('.'), dependencies: client_dep)
test('GTK desktop controller', controller_test)

workspace_test = executable('metiq-workspace-test', '../../tests/workspace.c', 'contexts.c', app_sources, app_ui,
  dependencies: [client_dep, soup, gtk, adw])
dbus_session = find_program('dbus-run-session', required: false)
xvfb = find_program('xvfb-run', required: false)
workspace_test_env = ['GTK_A11Y=test',
  'METIQ_WSS_FIXTURES=' + meson.project_source_root() / contract / 'fixtures/wss']
if xvfb.found() and dbus_session.found()
  # The Linux native CI lane runs Meson tests without an outer X server.
  test('GTK workspace', xvfb, args: ['-a', dbus_session.full_path(), '--', workspace_test], env: workspace_test_env)
elif dbus_session.found()
  test('GTK workspace', dbus_session, args: ['--', workspace_test], env: workspace_test_env)
else
  test('GTK workspace', workspace_test, env: workspace_test_env)
endif

if get_option('relay_chat').enabled()
  signer_panels_test = executable('metiq-signer-panels-test', '../../tests/signer-panels.c',
    'signer-identity.c', include_directories: include_directories('.'), dependencies: panels_dep)
  signer_panels_env = ['GTK_A11Y=test', 'G_DEBUG=fatal-warnings', 'GSETTINGS_BACKEND=memory']
  if xvfb.found() and dbus_session.found()
    test('Grotto static GType and GResource smoke', xvfb,
      args: ['-a', dbus_session.full_path(), '--', signer_panels_test], env: signer_panels_env)
  else
    test('Grotto static GType and GResource smoke', signer_panels_test, env: signer_panels_env)
  endif
  test('metiq-desktop static signer link', find_program('sh'),
    args: [files('../../tests/static-signer-link.sh'), desktop_app])
endif
