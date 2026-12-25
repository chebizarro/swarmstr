/* Workspace adapters: every external entry resolves to a local destination. */
static json_t *entry_profile(WorkspaceWindow *w, const char *id)
{
    for (guint i = 0; id && i < w->desktop->rows->len; i++) {
        json_t *row = w->desktop->rows->pdata[i];
        const char *key = app_string(row, "id");
        if (key && !g_ascii_strcasecmp(key, id)) return row;
    }
    return NULL;
}

static DaemonContext *navigation_context(WorkspaceWindow *w, json_t *row, gboolean start)
{
    gboolean created;
    DaemonContext *target = daemon_contexts_get(w->desktop->contexts, row, &created);
    if (target && created)
        app_controller_navigation_only(daemon_context_controller(target), TRUE);
    if (target && start && app_controller_state(daemon_context_controller(target)) == APP_DISCONNECTED)
        app_controller_connect(daemon_context_controller(target), row, NULL, FALSE);
    return target;
}

static gboolean visible_session(AppController *c, const char *key)
{
    if (!c || !key || !app_controller_sessions_current(c) ||
        !app_os_can_open(c, METIQ_DESKTOP_FEATURE_sessions) || !app_os_can_open(c, METIQ_DESKTOP_FEATURE_history)) return FALSE;
    const json_t *rows = json_object_get(app_controller_sessions(c), "sessions");
    size_t i; json_t *row;
    json_array_foreach(rows, i, row)
        if (!g_strcmp0(key, app_string(row, "key"))) return TRUE;
    return FALSE;
}

static void entry_unavailable(WorkspaceWindow *w)
{
    navigate(w, METIQ_DESKTOP_ROUTE_overview, FALSE);
    GtkStack *pages = GTK_STACK(UI(w, "workspace_pages"));
    GtkWidget *page = gtk_stack_get_child_by_name(pages, "unavailable-link");
    if (!page) {
        AdwStatusPage *status = ADW_STATUS_PAGE(adw_status_page_new());
        adw_status_page_set_title(status, "Link Unavailable");
        adw_status_page_set_icon_name(status, "insert-link-symbolic");
        page = GTK_WIDGET(status);
        gtk_stack_add_named(pages, page, "unavailable-link");
    }
    gtk_stack_set_visible_child(pages, page);
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split")), TRUE);
}

static void resolve_link(WorkspaceWindow *w)
{
    const DesktopLink *link = w->link;
    if (!link) return;
    AppController *c = daemon_context_controller(w->link_context);
    AppState state = c ? app_controller_state(c) : APP_DISCONNECTED;
    gboolean sessions = c && app_controller_sessions_current(c);
    LinkResolution decision = desktop_link_resolve(link, TRUE, c != NULL,
        state == APP_LOADING || state == APP_RECONNECTING, app_os_can_open(c, link->feature),
        sessions || w->link_sessions_failed, app_os_can_open(c, METIQ_DESKTOP_FEATURE_sessions),
        visible_session(c, link->session));
    if (decision == LINK_WAIT) return;
    g_autoptr(DesktopLink) resolved = g_steal_pointer(&w->link);
    DaemonContext *target = w->link_context;
    w->link_context = NULL;
    if (decision != LINK_NAVIGATE) { entry_unavailable(w); return; }
    bind_profile(w, daemon_context_profile(target), NULL, FALSE, FALSE);
    if (resolved->session) select_session(w, resolved->session, NULL);
    else navigate(w, resolved->section, TRUE);
}

void workspace_open_link(Desktop *desktop, const char *raw)
{
    if (desktop->quitting || !app_os_local(METIQ_DESKTOP_FEATURE_deep_links)) return;
    desktop->launch_link = TRUE;
    workspace_open(desktop);
    desktop->launch_link = FALSE;
    WorkspaceWindow *w = desktop->workspace;
    if (!w) return;
    g_clear_pointer(&w->link, desktop_link_free);
    w->link_context = NULL;
    w->link_sessions_failed = FALSE;
    w->link = desktop_link_parse(raw);
    if (!w->link) { entry_unavailable(w); return; }
    json_t *profile = entry_profile(w, w->link->profile);
    if (profile) {
        w->link_context = navigation_context(w, profile, FALSE);
        AppController *c = daemon_context_controller(w->link_context);
        if (c && app_controller_state(c) == APP_DISCONNECTED)
            app_controller_connect(c, profile, NULL, FALSE);
    }
    if (w->link) resolve_link(w);
}

typedef struct {
    GtkWindow *window;
    GtkStringList *names;
    GtkWindow *parent;
    AppFence fence;
} QuickDraft;

static void quick_draft_agents(SurfaceStatus status, const json_t *value, gpointer data)
{
    QuickDraft *draft = data;
    WorkspaceWindow *w = g_object_get_data(G_OBJECT(draft->parent), "metiq-workspace");
    if (w && status == SURFACE_OK && gtk_widget_get_visible(GTK_WIDGET(draft->window)) &&
        same_connection(w, draft->fence)) {
        const json_t *agents = json_object_get(value, "agents");
        json_t *row; size_t i;
        json_array_foreach(agents, i, row) {
            const char *id = app_string(row, "agent_id");
            if (id && *id) gtk_string_list_append(draft->names, id);
        }
    }
    g_object_unref(draft->parent);
    g_object_unref(draft->names);
    g_object_unref(draft->window);
    g_free(draft);
}

static void draft_agent_changed(GtkDropDown *picker, GParamSpec *spec G_GNUC_UNUSED, GtkWidget *editor)
{
    gtk_text_buffer_set_text(gtk_text_view_get_buffer(GTK_TEXT_VIEW(editor)), "", -1);
    guint pos = gtk_drop_down_get_selected(picker);
    gtk_widget_set_sensitive(editor, pos != GTK_INVALID_LIST_POSITION && pos != 0);
}

static GtkWindow *entry_window(WorkspaceWindow *w, const char *title, GtkWidget **content)
{
    GtkWindow *window = GTK_WINDOW(gtk_window_new());
    gtk_window_set_title(window, title);
    gtk_window_set_transient_for(window, w->window);
    gtk_window_set_modal(window, TRUE);
    gtk_window_set_destroy_with_parent(window, TRUE);
    gtk_window_set_default_size(window, 485, 320);
    *content = gtk_box_new(GTK_ORIENTATION_VERTICAL, 10);
    gtk_widget_set_margin_top(*content, 14); gtk_widget_set_margin_bottom(*content, 14);
    gtk_widget_set_margin_start(*content, 14); gtk_widget_set_margin_end(*content, 14);
    gtk_window_set_child(window, *content);
    return window;
}

static void quick_entry(WorkspaceWindow *w)
{
    workspace_open(w->desktop);
    AppController *c = controller(w);
    if (!app_os_can_open(c, METIQ_DESKTOP_FEATURE_agents_read)) {
        toast(w, "Connect to a daemon with agent access to open Quick Entry");
        return;
    }
    GtkWidget *box;
    GtkWindow *window = entry_window(w, "Quick Entry", &box);
    g_autofree char *profile = g_strdup_printf("Daemon: %s", app_string(w->profile, "id"));
    gtk_box_append(GTK_BOX(box), gtk_label_new(profile));
    GtkStringList *names = gtk_string_list_new((const char *[]){"Choose an Agent", NULL});
    GtkWidget *picker = gtk_drop_down_new(G_LIST_MODEL(g_object_ref(names)), NULL);
    accessible(picker, "Agent");
    gtk_box_append(GTK_BOX(box), picker);
    GtkWidget *scroll = gtk_scrolled_window_new();
    gtk_widget_set_vexpand(scroll, TRUE);
    GtkWidget *editor = gtk_text_view_new();
    accessible(editor, "Unsent Draft");
    gtk_widget_set_sensitive(editor, FALSE);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), editor);
    gtk_box_append(GTK_BOX(box), scroll);
    gtk_box_append(GTK_BOX(box), gtk_label_new("Local draft only. Closing this window discards it."));
    if (allows(w, METIQ_DESKTOP_FEATURE_talk_relay)) {
        GtkWidget *talk = gtk_button_new_with_label("Talk…");
        gtk_box_append(GTK_BOX(box), talk);
        g_signal_connect(talk, "clicked", G_CALLBACK(open_talk), w);
    }
    g_signal_connect(picker, "notify::selected", G_CALLBACK(draft_agent_changed), editor);
    gtk_window_set_focus(window, picker);
    gtk_window_present(window);
    QuickDraft *draft = g_new(QuickDraft, 1);
    *draft = (QuickDraft){g_object_ref(window), names, g_object_ref(w->window), window_fence(w)};
    g_autoptr(json_t) params = json_object();
    app_surface_call(c, app_surface_feature(METIQ_DESKTOP_FEATURE_agents_read), METIQ_DESKTOP_METHOD_agents_list,
                     params, quick_draft_agents, draft);
}

typedef struct {
    WorkspaceWindow *w;
    char *id, *session;
    const char *section;
    char *search;
} PaletteItem;

static void palette_item_free(gpointer data)
{
    PaletteItem *item = data;
    g_free(item->id); g_free(item->session); g_free(item->search); g_free(item);
}

static void palette_add(GtkListBox *list, WorkspaceWindow *w, const char *label, const char *id,
                        const char *section, const char *session)
{
    GtkListBoxRow *row = GTK_LIST_BOX_ROW(gtk_list_box_row_new());
    GtkWidget *title = gtk_label_new(label);
    gtk_label_set_xalign(GTK_LABEL(title), 0);
    gtk_widget_set_margin_top(title, 6); gtk_widget_set_margin_bottom(title, 6);
    gtk_list_box_row_set_child(row, title);
    PaletteItem *item = g_new(PaletteItem, 1);
    *item = (PaletteItem){w, g_strdup(id), g_strdup(session), section, g_utf8_casefold(label, -1)};
    g_object_set_data_full(G_OBJECT(row), "item", item, palette_item_free);
    gtk_list_box_append(list, GTK_WIDGET(row));
}

static gboolean palette_filter(GtkListBoxRow *row, gpointer data)
{
    PaletteItem *item = g_object_get_data(G_OBJECT(row), "item");
    g_autofree char *query = g_utf8_casefold(gtk_editable_get_text(GTK_EDITABLE(data)), -1);
    return strstr(item->search, query) != NULL;
}

static void palette_search(GtkSearchEntry *search G_GNUC_UNUSED, GtkListBox *list)
{
    gtk_list_box_invalidate_filter(list);
}

static void palette_select(GtkListBox *list G_GNUC_UNUSED, GtkListBoxRow *row, GtkWindow *window)
{
    PaletteItem *item = g_object_get_data(G_OBJECT(row), "item");
    WorkspaceWindow *w = item->w;
    if (item->id) {
        json_t *profile = entry_profile(w, item->id);
        if (!profile) return;
        DaemonContext *target = navigation_context(w, profile, !item->session);
        if (!target || (item->session && !visible_session(daemon_context_controller(target), item->session))) return;
        bind_profile(w, daemon_context_profile(target), NULL, FALSE, FALSE);
    }
    if (item->session) select_session(w, item->session, NULL);
    else navigate(w, item->section, TRUE);
    gtk_window_destroy(window);
}

static void palette_open(WorkspaceWindow *w)
{
    GtkWidget *box;
    GtkWindow *window = entry_window(w, "Command Palette", &box);
    GtkWidget *search = gtk_search_entry_new();
    accessible(search, "Search daemons, agents, sessions and routes");
    gtk_box_append(GTK_BOX(box), search);
    GtkWidget *scroll = gtk_scrolled_window_new();
    gtk_widget_set_vexpand(scroll, TRUE);
    GtkListBox *list = GTK_LIST_BOX(gtk_list_box_new());
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), GTK_WIDGET(list));
    gtk_box_append(GTK_BOX(box), scroll);
    gtk_list_box_set_filter_func(list, palette_filter, search, NULL);
    g_signal_connect(search, "search-changed", G_CALLBACK(palette_search), list);
    g_signal_connect(list, "row-activated", G_CALLBACK(palette_select), window);
    for (guint i = 0; metiq_desktop_routes[i]; i++)
        palette_add(list, w, section_title(metiq_desktop_routes[i]), NULL, metiq_desktop_routes[i], NULL);
    for (guint i = 0; i < w->desktop->rows->len; i++) {
        json_t *profile = w->desktop->rows->pdata[i];
        const char *id = app_string(profile, "id");
        g_autofree char *label = g_strdup_printf("Daemon: %s", app_string(profile, "endpoint"));
        palette_add(list, w, label, id, METIQ_DESKTOP_ROUTE_overview, NULL);
    }
    AppController *c = controller(w);
    g_autoptr(GHashTable) agents = g_hash_table_new(g_str_hash, g_str_equal);
    if (app_os_can_open(c, METIQ_DESKTOP_FEATURE_sessions) && app_controller_sessions_current(c)) {
        const json_t *rows = json_object_get(app_controller_sessions(c), "sessions");
        size_t i; json_t *row;
        json_array_foreach(rows, i, row) {
            const char *id = app_string(w->profile, "id"), *key = app_string(row, "key"), *agent = app_string(row, "agentId");
            if (visible_session(c, key)) {
                g_autofree char *label = g_strdup_printf("Session: %s", key);
                palette_add(list, w, label, id, METIQ_DESKTOP_ROUTE_chat, key);
            }
            if (agent && visible_session(c, key) && app_os_can_open(c, METIQ_DESKTOP_FEATURE_agents_read) &&
                g_hash_table_add(agents, (gpointer)agent)) {
                g_autofree char *label = g_strdup_printf("Agent: %s — %s", agent, key);
                palette_add(list, w, label, id, METIQ_DESKTOP_ROUTE_chat, key);
            }
        }
    }
    gtk_window_set_focus(window, search);
    gtk_window_present(window);
}

static void hotkey_changed(AdwComboRow *row, GParamSpec *spec G_GNUC_UNUSED, WorkspaceWindow *w)
{
    global_shortcut_configure(w->desktop->shortcut, adw_combo_row_get_selected(row));
    adw_action_row_set_subtitle(ADW_ACTION_ROW(row), global_shortcut_status(w->desktop->shortcut));
}


static void talk_hotkey_changed(AdwComboRow *row, GParamSpec *spec G_GNUC_UNUSED, WorkspaceWindow *w)
{
    global_shortcut_configure(w->desktop->talk_shortcut, adw_combo_row_get_selected(row));
    adw_action_row_set_subtitle(ADW_ACTION_ROW(row), global_shortcut_status(w->desktop->talk_shortcut));
}
