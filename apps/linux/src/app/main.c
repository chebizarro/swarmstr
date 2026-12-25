#include "workspace.h"

#ifndef METIQ_SMOKE
#define METIQ_FLAGS G_APPLICATION_HANDLES_COMMAND_LINE
#else
#define METIQ_FLAGS G_APPLICATION_NON_UNIQUE
#endif

static void activate(GApplication *app G_GNUC_UNUSED, gpointer data)
{
    workspace_open(data);
}

#ifndef METIQ_SMOKE
static int command_line(GApplication *app, GApplicationCommandLine *cmd, Desktop *w)
{
    GVariantDict *options = g_application_command_line_get_options_dict(cmd);
    w->launch_hidden = g_variant_dict_contains(options, "background");
    int argc;
    g_auto(GStrv) argv = g_application_command_line_get_arguments(cmd, &argc);
    const char *link = NULL;
    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "--background")) continue;
        if (link) return 2;
        link = argv[i];
    }
    if (link) workspace_open_link(w, link);
    else g_application_activate(app);
    w->launch_hidden = FALSE;
    return 0;
}
#endif

int main(int argc, char **argv)
{
    g_autoptr(AdwApplication) app = adw_application_new(METIQ_APP_ID, METIQ_FLAGS);
    Desktop w = {.app = app};
    workspace_install_actions(&w);
#ifndef METIQ_SMOKE
    g_application_add_main_option(G_APPLICATION(app), "background", 0, G_OPTION_FLAG_NONE,
                                  G_OPTION_ARG_NONE, "Run without an open window", NULL);
    g_signal_connect(app, "command-line", G_CALLBACK(command_line), &w);
#endif
#ifdef METIQ_HAVE_PORTAL
    w.portal_cancel = g_cancellable_new();
#endif
    g_signal_connect(app, "activate", G_CALLBACK(activate), &w);
    int status = g_application_run(G_APPLICATION(app), argc, argv);
    global_shortcut_free(w.shortcut);
    global_shortcut_free(w.talk_shortcut);
    app_os_free(w.os);
    workspace_free(w.workspace);
    daemon_contexts_free(w.contexts);
    g_clear_pointer(&w.rows, g_ptr_array_unref);
    metiq_profile_store_free(w.store);
    metiq_vault_unref(w.vault);
    g_free(w.selected_path);
    g_free(w.selected_id);
#ifdef METIQ_HAVE_PORTAL
    g_clear_object(&w.portal_cancel);
    g_clear_object(&w.portal);
#endif
    return status ? status : w.exit_status;
}
