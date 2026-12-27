/* Memory-specific composition of GTK controls; the drawing mirrors the numbered,
 * keyboard-accessible record and edge controls below it. */
static const char *const link_kinds[] = {"related_to", "supports", "refines", "part_of", "caused_by", "contradicts",
    "supersedes", "derived_from", "mentions", NULL};

static gboolean editable_link(const json_t *edge)
{
    const char *type = app_string(edge, "type");
    for (guint i = 0; i < 6; i++) if (!g_strcmp0(type, link_kinds[i])) return TRUE;
    return FALSE;
}

static char *node_key(const json_t *node)
{
    const char *kind = app_string(node, "kind"), *id = app_string(node, "id");
    return kind && id && *id ? g_strdup_printf("%s:%s", kind, id) : NULL;
}

static const char *node_name(const json_t *node)
{
    const char *name = app_string(json_object_get(node, "record"), "subject");
    if (!name || !*name) name = app_string(node, "label");
    return name && *name ? name : app_string(node, "id");
}

static guint node_index(Page *p, const json_t *ref)
{
    g_autofree char *key = node_key(ref);
    return key ? GPOINTER_TO_UINT(g_hash_table_lookup(p->graph_index, key)) : 0;
}

static void reset_evidence(Page *p)
{
    clear(p->graph_evidence);
    g_clear_pointer(&p->evidence_edge, json_decref);
    g_clear_pointer(&p->evidence_cursor, g_free);
}

static void reset_graph(Page *p)
{
    reset_evidence(p);
    clear(p->graph_rows);
    json_array_clear(p->graph_nodes); json_array_clear(p->graph_edges);
    g_hash_table_remove_all(p->graph_index); g_hash_table_remove_all(p->edge_ids);
    g_clear_pointer(&p->graph_cursor, g_free);
    p->graph_truncated = FALSE;
}

static void graph_read(Page *p, json_t *query, const char *cursor)
{
    g_autoptr(json_t) params = json_copy(query);
    json_incref(query);
    g_clear_pointer(&p->graph_query, json_decref);
    p->graph_query = query;
    if (cursor) json_object_set_new(params, "cursor", json_string(cursor));
    else reset_graph(p);
    call(p, METHOD(memory_graph_get), params, params);
}

static void graph_refresh(Page *p)
{
    if (p->busy || !p->graph_pending || !p->graph_query || !allows(p->controller, METHOD(memory_graph_get))) return;
    p->graph_pending = FALSE;
    graph_read(p, p->graph_query, NULL);
}

static void graph_show(GtkButton *w, Page *p)
{
    const json_t *node = g_object_get_data(G_OBJECT(w), "graph-node");
    g_autoptr(json_t) query = json_pack("{s:i}", "limit", 30);
    if (node) json_object_set_new(query, "root", json_pack("{s:s,s:s}", "kind", app_string(node, "kind"), "id", app_string(node, "id")));
    guint scope = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->graph_scope));
    guint type = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->graph_type));
    g_autofree char *tag = input(p->graph_tag);
    if (scope > 0 && scope < G_N_ELEMENTS(scopes) - 1) json_object_set_new(query, "scopes", json_pack("[s]", scopes[scope]));
    if (type > 0 && type < G_N_ELEMENTS(link_kinds)) json_object_set_new(query, "linkTypes", json_pack("[s]", link_kinds[type - 1]));
    if (*tag) json_object_set_new(query, "tags", json_pack("[s]", tag));
    graph_read(p, query, NULL);
}

static void graph_more(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (p->graph_cursor && p->graph_query) graph_read(p, p->graph_query, p->graph_cursor);
}

static void graph_point(guint index, int width, double *x, double *y)
{
    *x = width * ((index - 1) % 5 + 0.5) / 5;
    *y = ((index - 1) / 5) * 42 + 21;
}

static void graph_draw(GtkDrawingArea *area, cairo_t *cr, int width, int height G_GNUC_UNUSED, gpointer data)
{
    Page *p = data;
    GdkRGBA color;
    gtk_widget_get_color(GTK_WIDGET(area), &color);
    size_t i;
    json_t *edge;
    cairo_set_source_rgba(cr, color.red, color.green, color.blue, color.alpha * 0.5);
    cairo_set_line_width(cr, 1.5);
    json_array_foreach(p->graph_edges, i, edge) {
        guint from = node_index(p, json_object_get(edge, "source")), to = node_index(p, json_object_get(edge, "target"));
        if (!from || !to) continue;
        double x, y;
        graph_point(from, width, &x, &y); cairo_move_to(cr, x, y);
        graph_point(to, width, &x, &y); cairo_line_to(cr, x, y);
    }
    cairo_stroke(cr);
    for (i = 1; i <= json_array_size(p->graph_nodes); i++) {
        double x, y;
        graph_point(i, width, &x, &y);
        cairo_arc(cr, x, y, 13, 0, 2 * G_PI);
        cairo_set_source_rgba(cr, color.red, color.green, color.blue, color.alpha);
        cairo_fill(cr);
        cairo_set_source_rgb(cr, 1 - color.red, 1 - color.green, 1 - color.blue);
        g_autofree char *number = g_strdup_printf("%zu", i);
        g_autoptr(PangoLayout) layout = gtk_widget_create_pango_layout(GTK_WIDGET(area), number);
        int w, h;
        pango_layout_get_pixel_size(layout, &w, &h);
        cairo_move_to(cr, x - w / 2.0, y - h / 2.0);
        pango_cairo_show_layout(cr, layout);
    }
}

static void evidence_read(Page *p, const char *cursor)
{
    if (!p->evidence_edge) return;
    g_autoptr(json_t) params = json_pack("{s:s,s:i}", "linkId", app_string(p->evidence_edge, "id"), "limit", 30);
    if (cursor) json_object_set_new(params, "cursor", json_string(cursor));
    else {
        clear(p->evidence_rows);
        g_clear_pointer(&p->evidence_cursor, g_free);
        gtk_widget_set_visible(p->evidence_more, FALSE);
    }
    call(p, METHOD(memory_graph_link_evidence), params, params);
}

static void more_evidence(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (p->evidence_cursor) evidence_read(p, p->evidence_cursor);
}

static json_t *edge_mutation(const json_t *edge)
{
    return json_pack("{s:s,s:s}", "id", app_string(edge, "id"), "expectedRevision", app_string(edge, "revision"));
}

static void save_confidence(GtkButton *w, Page *p)
{
    GtkWidget *control = g_object_get_data(G_OBJECT(w), "confidence");
    if (!p->evidence_edge || !control) return;
    g_autoptr(json_t) params = edge_mutation(p->evidence_edge);
    json_object_set_new(params, "confidence", json_real(gtk_spin_button_get_value(GTK_SPIN_BUTTON(control))));
    call(p, METHOD(memory_link_put), params, params);
}

static void graph_remove_response(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "memory-page") : NULL;
    if (!p || p->confirmation != ADW_DIALOG(dialog)) return;
    p->confirmation = NULL;
    if (r->epoch != p->epoch || r->target != p->evidence_edge || g_strcmp0(response, "remove")) return;
    g_autoptr(json_t) params = edge_mutation(r->target);
    call(p, METHOD(memory_link_remove), params, params);
}

static void confirmation_free(gpointer, GClosure *);

static void graph_remove(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (p->confirmation || !p->evidence_edge) return;
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new("Remove Link?", "The link will be removed from the memory graph."));
    p->confirmation = ADW_DIALOG(dialog);
    adw_alert_dialog_add_responses(dialog, "cancel", "Cancel", "remove", "Remove Link", NULL);
    adw_alert_dialog_set_close_response(dialog, "cancel");
    adw_alert_dialog_set_default_response(dialog, "cancel");
    adw_alert_dialog_set_response_appearance(dialog, "remove", ADW_RESPONSE_DESTRUCTIVE);
    g_signal_connect_data(dialog, "response", G_CALLBACK(graph_remove_response),
        request_new(p, METHOD(memory_link_remove), p->evidence_edge), confirmation_free, 0);
    adw_dialog_present(p->confirmation, p->root);
}

static void graph_edge_clicked(GtkButton *w, Page *p)
{
    json_t *edge = g_object_get_data(G_OBJECT(w), "graph-edge");
    if (!edge) return;
    reset_evidence(p);
    p->evidence_edge = json_incref(edge);
    gtk_box_append(GTK_BOX(p->graph_evidence), label("Link Evidence and Actions"));
    if (editable_link(edge) && allows(p->controller, METHOD(memory_link_put))) {
        GtkWidget *confidence = gtk_spin_button_new_with_range(0, 1, 0.01);
        gtk_spin_button_set_value(GTK_SPIN_BUTTON(confidence), json_number_value(json_object_get(edge, "confidence")));
        named(p->graph_evidence, confidence, "Link _Confidence");
        GtkWidget *save = button(p->graph_evidence, "_Save Confidence", G_CALLBACK(save_confidence), p);
        g_object_set_data(G_OBJECT(save), "confidence", confidence);
    }
    if (editable_link(edge) && allows(p->controller, METHOD(memory_link_remove)))
        button(p->graph_evidence, "_Remove Link…", G_CALLBACK(graph_remove), p);
    if (allows(p->controller, METHOD(memory_graph_link_evidence))) {
        p->evidence_rows = box(p->graph_evidence);
        p->evidence_more = button(p->graph_evidence, "More _Evidence", G_CALLBACK(more_evidence), p);
        evidence_read(p, NULL);
    }
}

static void graph_add(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    guint from = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->link_source));
    guint to = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->link_target));
    guint kind = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->link_type));
    GtkStringObject *source = gtk_drop_down_get_selected_item(GTK_DROP_DOWN(p->link_source));
    GtkStringObject *target = gtk_drop_down_get_selected_item(GTK_DROP_DOWN(p->link_target));
    const char *source_id = source ? g_object_get_data(G_OBJECT(source), "lineage-id") : NULL;
    const char *target_id = target ? g_object_get_data(G_OBJECT(target), "lineage-id") : NULL;
    if (from == to || !source_id || !target_id || kind >= 6) {
        set_notice(p, "Select two different records and a link type.");
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s}", "sourceId", source_id, "targetId", target_id, "type", link_kinds[kind]);
    call(p, METHOD(memory_link_put), params, params);
}

static void display_graph(Page *p, const json_t *reply)
{
    json_t *items = json_object_get(reply, "nodes"), *node;
    size_t i;
    json_array_foreach(items, i, node) {
        const char *kind = app_string(node, "kind"), *id = app_string(node, "id");
        g_autofree char *key = node_key(node);
        if (!key || g_hash_table_contains(p->graph_index, key)) continue;
        const json_t *record = json_object_get(node, "record");
        gboolean lineage = !strcmp(kind, "lineage") && app_string(record, "id") &&
            !g_strcmp0(id, app_string(record, "lineageId")) &&
            !g_strcmp0(app_string(record, "id"), app_string(json_object_get(record, "reference"), "id"));
        if (!lineage && (strcmp(kind, "entity") || !app_string(node, "label"))) continue;
        json_array_append(p->graph_nodes, node);
        g_hash_table_insert(p->graph_index, g_steal_pointer(&key), GUINT_TO_POINTER(json_array_size(p->graph_nodes)));
    }
    items = json_object_get(reply, "edges");
    json_t *edge;
    json_array_foreach(items, i, edge) {
        const char *id = app_string(edge, "id");
        if (id && app_string(edge, "type") && app_string(edge, "revision") && g_hash_table_add(p->edge_ids, g_strdup(id)))
            json_array_append(p->graph_edges, edge);
    }
    g_free(p->graph_cursor);
    p->graph_cursor = g_strdup(app_string(reply, "nextCursor"));
    p->graph_truncated |= json_is_true(json_object_get(reply, "truncated"));

    clear(p->graph_rows);
    if (!json_array_size(p->graph_nodes)) gtk_box_append(GTK_BOX(p->graph_rows), label("No records in this graph."));
    else {
        GtkWidget *drawing = gtk_drawing_area_new();
        gtk_drawing_area_set_content_height(GTK_DRAWING_AREA(drawing), ((json_array_size(p->graph_nodes) + 4) / 5) * 42);
        gtk_drawing_area_set_draw_func(GTK_DRAWING_AREA(drawing), graph_draw, p, NULL);
        gtk_box_append(GTK_BOX(p->graph_rows), drawing);
    }
    g_autoptr(GListStore) records = g_list_store_new(GTK_TYPE_STRING_OBJECT);
    json_array_foreach(p->graph_nodes, i, node) {
        const char *name = node_name(node);
        g_autofree char *title = g_strdup_printf("%zu. %s", i + 1, name);
        GtkWidget *row = box(p->graph_rows);
        gtk_box_append(GTK_BOX(row), label(title));
        json_t *record = json_object_get(node, "record");
        if (record) {
            g_autoptr(GtkStringObject) option = gtk_string_object_new(title);
            g_object_set_data_full(G_OBJECT(option), "lineage-id", g_strdup(app_string(node, "id")), g_free);
            g_list_store_append(records, option);
            if (memory_readable(p)) {
                GtkWidget *open = button(row, "_Open Graph Record", G_CALLBACK(open_record), p);
                g_object_set_data_full(G_OBJECT(open), "memory-row", json_incref(record), (GDestroyNotify)json_decref);
            }
        }
        GtkWidget *focus = button(row, "_Focus Graph", G_CALLBACK(graph_show), p);
        g_object_set_data_full(G_OBJECT(focus), "graph-node", json_incref(node), (GDestroyNotify)json_decref);
    }
    json_array_foreach(p->graph_edges, i, edge) {
        guint a = node_index(p, json_object_get(edge, "source")), b = node_index(p, json_object_get(edge, "target"));
        if (!a || !b) continue;
        g_autofree char *title = g_strdup_printf("%s → %s → %s", node_name(json_array_get(p->graph_nodes, a - 1)),
            app_string(edge, "type"), node_name(json_array_get(p->graph_nodes, b - 1)));
        GtkWidget *w = button(p->graph_rows, "Link", G_CALLBACK(graph_edge_clicked), p);
        gtk_button_set_use_underline(GTK_BUTTON(w), FALSE);
        gtk_button_set_label(GTK_BUTTON(w), title);
        g_object_set_data_full(G_OBJECT(w), "graph-edge", json_incref(edge), (GDestroyNotify)json_decref);
    }
    if (allows(p->controller, METHOD(memory_link_put)) && g_list_model_get_n_items(G_LIST_MODEL(records)) >= 2) {
        const char *const writable[] = {"related_to", "supports", "refines", "part_of", "caused_by", "contradicts", NULL};
        p->link_source = gtk_drop_down_new(G_LIST_MODEL(g_object_ref(records)),
            gtk_property_expression_new(GTK_TYPE_STRING_OBJECT, NULL, "string"));
        p->link_target = gtk_drop_down_new(G_LIST_MODEL(g_object_ref(records)),
            gtk_property_expression_new(GTK_TYPE_STRING_OBJECT, NULL, "string"));
        gtk_drop_down_set_selected(GTK_DROP_DOWN(p->link_target), 1);
        p->link_type = gtk_drop_down_new_from_strings(writable);
        named(p->graph_rows, p->link_source, "Source _Record");
        named(p->graph_rows, p->link_target, "_Target Record");
        named(p->graph_rows, p->link_type, "New Lin_k Type");
        button(p->graph_rows, "Add _Link", G_CALLBACK(graph_add), p);
    }
    if (p->graph_truncated) gtk_box_append(GTK_BOX(p->graph_rows), label("Graph is truncated. Narrow the filters or focus a record."));
    if (p->graph_cursor) button(p->graph_rows, "More Graph _Results", G_CALLBACK(graph_more), p);
}

static void graph_reply(Page *p, Request *r, SurfaceStatus status, const json_t *payload)
{
    if (r->revision != p->revision) return;
    if (!strcmp(r->method, METHOD(memory_graph_get))) {
        if (status == SURFACE_CURSOR_STALE && json_object_get(r->target, "cursor")) graph_read(p, p->graph_query, NULL);
        else if (status == SURFACE_OK) display_graph(p, payload);
        else set_notice(p, "Could not read the memory graph.");
    } else if (!strcmp(r->method, METHOD(memory_graph_link_evidence))) {
        if (status == SURFACE_CURSOR_STALE && json_object_get(r->target, "cursor")) evidence_read(p, NULL);
        else if (status == SURFACE_OK) {
            json_t *items = json_object_get(payload, "items"), *item;
            size_t i;
            json_array_foreach(items, i, item) {
                g_autofree char *text = g_strdup_printf("%s: %s", app_string(item, "role") ?: "", app_string(item, "version_id") ?: "");
                gtk_box_append(GTK_BOX(p->evidence_rows), label(text));
            }
            g_free(p->evidence_cursor);
            p->evidence_cursor = g_strdup(app_string(payload, "nextCursor"));
            gtk_widget_set_visible(p->evidence_more, p->evidence_cursor != NULL);
            if (!gtk_widget_get_first_child(p->evidence_rows)) gtk_box_append(GTK_BOX(p->evidence_rows), label("No admitted evidence."));
        } else set_notice(p, "Could not read link evidence.");
    } else {
        gboolean confirmed = FALSE;
        if (status == SURFACE_OK) {
            const char *expected = app_string(r->target, "expectedRevision");
            if (!strcmp(r->method, METHOD(memory_link_remove)))
                confirmed = json_is_true(json_object_get(payload, "removed")) && !g_strcmp0(app_string(payload, "id"), app_string(r->target, "id"));
            else {
                const json_t *edge = json_object_get(payload, "edge");
                const char *id = app_string(edge, "id"), *revision = app_string(edge, "revision");
                confirmed = id && revision && (!expected || (strcmp(expected, revision) && !g_strcmp0(id, app_string(r->target, "id"))));
            }
        }
        reset_graph(p);
        p->graph_pending = TRUE;
        if (!confirmed) set_notice(p, "Link change not confirmed. The graph will reload.");
    }
}

static void graph_widgets(Page *p)
{
    static const char *const filters[] = {"Any Link Type", "related_to", "supports", "refines", "part_of", "caused_by",
        "contradicts", "supersedes", "derived_from", "mentions", NULL};
    p->graph_box = box(p->root);
    gtk_box_append(GTK_BOX(p->graph_box), label("Memory Graph"));
    p->graph_type = gtk_drop_down_new_from_strings(filters);
    named(p->graph_box, p->graph_type, "Graph _Link Type");
    p->graph_scope = gtk_drop_down_new_from_strings(scopes);
    named(p->graph_box, p->graph_scope, "Graph _Scope");
    p->graph_tag = entry(p->graph_box, "Graph _Tag");
    button(p->graph_box, "Show _Graph", G_CALLBACK(graph_show), p);
    p->graph_rows = box(p->graph_box);
    p->graph_evidence = box(p->graph_box);
}
