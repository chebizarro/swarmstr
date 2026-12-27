/* The diagram and the keyboard-operable inspector share the admitted graph. */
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
    gtk_widget_queue_draw(p->graph_canvas);
}

static void reset_graph(Page *p)
{
    reset_evidence(p);
    clear(p->graph_rows);
    json_array_clear(p->graph_nodes); json_array_clear(p->graph_edges);
    g_hash_table_remove_all(p->graph_index); g_hash_table_remove_all(p->edge_ids);
    g_clear_pointer(&p->graph_cursor, g_free);
    p->graph_truncated = FALSE;
    p->graph_selected = 0;
    clear(p->graph_node_detail);
    clear(p->graph_legend);
    gtk_widget_set_visible(p->graph_empty, TRUE);
    adw_status_page_set_title(ADW_STATUS_PAGE(p->graph_empty), "Memory Graph");
    gtk_widget_set_visible(p->graph_scroll, FALSE);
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

static void graph_point(Page *p, guint index, int width, double *x, double *y)
{
    *x = width * ((index - 1) % 3 + 0.5) / 3;
    *y = (((index - 1) / 3) * 96 + 48) * p->graph_zoom;
}

static guint link_style(const char *type)
{
    for (guint i = 0; link_kinds[i]; i++) if (!g_strcmp0(link_kinds[i], type)) return i;
    return 0;
}

static void graph_dash(cairo_t *cr, guint style)
{
    static const double patterns[][4] = {{0}, {7,4}, {2,3}, {10,3,2,3}, {4,3}, {13,5}, {1,4}, {8,2,2,2}, {5,2,1,2}};
    static const int lengths[] = {0,2,2,4,2,2,2,4,4};
    cairo_set_dash(cr, patterns[style], lengths[style], 0);
}

static void legend_line(GtkDrawingArea *area, cairo_t *cr, int width, int height, gpointer data)
{
    GdkRGBA color;
    gtk_widget_get_color(GTK_WIDGET(area), &color);
    gdk_cairo_set_source_rgba(cr, &color);
    graph_dash(cr, GPOINTER_TO_UINT(data));
    cairo_set_line_width(cr, 2);
    cairo_move_to(cr, 0, height / 2.0); cairo_line_to(cr, width, height / 2.0); cairo_stroke(cr);
}

static void graph_size(Page *p)
{
    gtk_drawing_area_set_content_width(GTK_DRAWING_AREA(p->graph_canvas), 510 * p->graph_zoom);
    gtk_drawing_area_set_content_height(GTK_DRAWING_AREA(p->graph_canvas),
        ((json_array_size(p->graph_nodes) + 2) / 3) * 96 * p->graph_zoom);
    gtk_widget_queue_draw(p->graph_canvas);
}

static void graph_zoom(GtkButton *w, Page *p)
{
    int step = GPOINTER_TO_INT(g_object_get_data(G_OBJECT(w), "zoom-step"));
    p->graph_zoom = step ? CLAMP(p->graph_zoom + step * .25, .75, 2.5) : 1;
    graph_size(p);
}

static void select_graph_node(Page *p, guint index)
{
    json_t *node = json_array_get(p->graph_nodes, index - 1);
    if (!node) return;
    reset_evidence(p);
    p->graph_selected = index;
    clear(p->graph_node_detail);
    GtkWidget *title = label(node_name(node));
    gtk_widget_add_css_class(title, "heading");
    gtk_box_append(GTK_BOX(p->graph_node_detail), title);
    json_t *record = json_object_get(node, "record");
    if (record && memory_readable(p)) {
        GtkWidget *open = button(p->graph_node_detail, "_Open Graph Record", G_CALLBACK(open_record), p);
        g_object_set_data_full(G_OBJECT(open), "memory-row", json_incref(record), (GDestroyNotify)json_decref);
    }
    GtkWidget *focus = button(p->graph_node_detail, "_Focus Graph Here", G_CALLBACK(graph_show), p);
    g_object_set_data_full(G_OBJECT(focus), "graph-node", json_incref(node), (GDestroyNotify)json_decref);
    gtk_widget_queue_draw(p->graph_canvas);
}

static void graph_node_clicked(GtkButton *w, Page *p)
{
    select_graph_node(p, GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(w), "node-index")));
}

static void graph_pan_begin(GtkGestureDrag *drag, double x G_GNUC_UNUSED, double y G_GNUC_UNUSED, Page *p)
{
    GtkScrolledWindow *scroll = GTK_SCROLLED_WINDOW(p->graph_scroll);
    p->graph_pan_x = gtk_adjustment_get_value(gtk_scrolled_window_get_hadjustment(scroll));
    p->graph_pan_y = gtk_adjustment_get_value(gtk_scrolled_window_get_vadjustment(scroll));
    gtk_gesture_set_state(GTK_GESTURE(drag), GTK_EVENT_SEQUENCE_CLAIMED);
}

static void graph_pan_update(GtkGestureDrag *drag G_GNUC_UNUSED, double x, double y, Page *p)
{
    GtkScrolledWindow *scroll = GTK_SCROLLED_WINDOW(p->graph_scroll);
    gtk_adjustment_set_value(gtk_scrolled_window_get_hadjustment(scroll), p->graph_pan_x - x);
    gtk_adjustment_set_value(gtk_scrolled_window_get_vadjustment(scroll), p->graph_pan_y - y);
}

static void graph_diagram_clicked(GtkGestureClick *gesture G_GNUC_UNUSED, int presses G_GNUC_UNUSED, double x, double y, Page *p)
{
    int width = gtk_widget_get_width(p->graph_canvas);
    for (guint i = 1; i <= json_array_size(p->graph_nodes); i++) {
        double cx, cy;
        graph_point(p, i, width, &cx, &cy);
        if (ABS(x - cx) <= 74 * p->graph_zoom && ABS(y - cy) <= 21 * p->graph_zoom) {
            select_graph_node(p, i);
            return;
        }
    }
}

static void graph_draw(GtkDrawingArea *area, cairo_t *cr, int width, int height G_GNUC_UNUSED, gpointer data)
{
    Page *p = data;
    GdkRGBA color;
    gtk_widget_get_color(GTK_WIDGET(area), &color);
    size_t i;
    json_t *edge;
    GdkRGBA background;
    if (!gtk_style_context_lookup_color(gtk_widget_get_style_context(GTK_WIDGET(area)), "view_bg_color", &background))
        background = (GdkRGBA){1 - color.red, 1 - color.green, 1 - color.blue, 1};
    gdk_cairo_set_source_rgba(cr, &background);
    cairo_paint(cr);
    json_array_foreach(p->graph_edges, i, edge) {
        guint from = node_index(p, json_object_get(edge, "source")), to = node_index(p, json_object_get(edge, "target"));
        if (!from || !to) continue;
        double x, y;
        graph_point(p, from, width, &x, &y); cairo_move_to(cr, x, y);
        graph_point(p, to, width, &x, &y); cairo_line_to(cr, x, y);
        gdk_cairo_set_source_rgba(cr, &color);
        cairo_set_line_width(cr, edge == p->evidence_edge ? 3 : 1.5);
        graph_dash(cr, link_style(app_string(edge, "type")));
        cairo_stroke(cr);
    }
    cairo_set_dash(cr, NULL, 0, 0);
    for (i = 1; i <= json_array_size(p->graph_nodes); i++) {
        double x, y;
        graph_point(p, i, width, &x, &y);
        cairo_save(cr);
        cairo_translate(cr, x, y);
        cairo_scale(cr, p->graph_zoom, p->graph_zoom);
        cairo_rectangle(cr, -74, -21, 148, 42);
        gdk_cairo_set_source_rgba(cr, &background);
        cairo_fill_preserve(cr);
        gdk_cairo_set_source_rgba(cr, &color);
        cairo_set_line_width(cr, i == p->graph_selected ? 3 : 1);
        cairo_stroke(cr);
        g_autoptr(PangoLayout) layout = gtk_widget_create_pango_layout(GTK_WIDGET(area), node_name(json_array_get(p->graph_nodes, i - 1)));
        pango_layout_set_width(layout, 136 * PANGO_SCALE);
        pango_layout_set_height(layout, -2);
        pango_layout_set_ellipsize(layout, PANGO_ELLIPSIZE_END);
        pango_layout_set_alignment(layout, PANGO_ALIGN_CENTER);
        int h;
        pango_layout_get_pixel_size(layout, NULL, &h);
        cairo_move_to(cr, -68, -h / 2.0);
        pango_cairo_show_layout(cr, layout);
        cairo_restore(cr);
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
    p->graph_selected = 0;
    clear(p->graph_node_detail);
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
    gboolean has_nodes = json_array_size(p->graph_nodes) > 0;
    gtk_widget_set_visible(p->graph_empty, !has_nodes);
    gtk_widget_set_visible(p->graph_scroll, has_nodes);
    adw_status_page_set_title(ADW_STATUS_PAGE(p->graph_empty), "No Records in This Graph");
    graph_size(p);
    clear(p->graph_legend);
    GtkWidget *heading = label("Nodes");
    gtk_widget_add_css_class(heading, "heading");
    gtk_box_append(GTK_BOX(p->graph_rows), heading);
    GtkWidget *nodes = boxed_rows(p->graph_rows);
    g_autoptr(GListStore) records = g_list_store_new(GTK_TYPE_STRING_OBJECT);
    json_array_foreach(p->graph_nodes, i, node) {
        const char *name = node_name(node);
        GtkWidget *choose = row_button(nodes, name, G_CALLBACK(graph_node_clicked), p);
        g_object_set_data(G_OBJECT(choose), "node-index", GUINT_TO_POINTER(i + 1));
        json_t *record = json_object_get(node, "record");
        if (record) {
            g_autoptr(GtkStringObject) option = gtk_string_object_new(name);
            g_object_set_data_full(G_OBJECT(option), "lineage-id", g_strdup(app_string(node, "id")), g_free);
            g_list_store_append(records, option);
        }
    }
    heading = label("Relations");
    gtk_widget_add_css_class(heading, "heading");
    gtk_box_append(GTK_BOX(p->graph_rows), heading);
    GtkWidget *relations = boxed_rows(p->graph_rows);
    guint styles = 0;
    json_array_foreach(p->graph_edges, i, edge) {
        guint a = node_index(p, json_object_get(edge, "source")), b = node_index(p, json_object_get(edge, "target"));
        if (!a || !b) continue;
        g_autofree char *title = g_strdup_printf("%s → %s → %s", node_name(json_array_get(p->graph_nodes, a - 1)),
            app_string(edge, "type"), node_name(json_array_get(p->graph_nodes, b - 1)));
        GtkWidget *w = row_button(relations, title, G_CALLBACK(graph_edge_clicked), p);
        g_object_set_data_full(G_OBJECT(w), "graph-edge", json_incref(edge), (GDestroyNotify)json_decref);
        guint style = link_style(app_string(edge, "type"));
        if (!(styles & (1u << style))) {
            styles |= 1u << style;
            GtkWidget *item = toolbar(p->graph_legend), *sample = gtk_drawing_area_new();
            gtk_drawing_area_set_content_width(GTK_DRAWING_AREA(sample), 34);
            gtk_drawing_area_set_draw_func(GTK_DRAWING_AREA(sample), legend_line, GUINT_TO_POINTER(style), NULL);
            gtk_box_append(GTK_BOX(item), sample);
            gtk_box_append(GTK_BOX(item), label(link_kinds[style]));
        }
    }
    if (allows(p->controller, METHOD(memory_link_put)) && g_list_model_get_n_items(G_LIST_MODEL(records)) >= 2) {
        const char *const writable[] = {"related_to", "supports", "refines", "part_of", "caused_by", "contradicts", NULL};
        p->link_source = gtk_drop_down_new(G_LIST_MODEL(g_object_ref(records)),
            gtk_property_expression_new(GTK_TYPE_STRING_OBJECT, NULL, "string"));
        p->link_target = gtk_drop_down_new(G_LIST_MODEL(g_object_ref(records)),
            gtk_property_expression_new(GTK_TYPE_STRING_OBJECT, NULL, "string"));
        gtk_drop_down_set_selected(GTK_DROP_DOWN(p->link_target), 1);
        p->link_type = gtk_drop_down_new_from_strings(writable);
        GtkWidget *add = gtk_expander_new("Add a Link");
        GtkWidget *fields = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
        gtk_box_append(GTK_BOX(p->graph_rows), add);
        gtk_expander_set_child(GTK_EXPANDER(add), fields);
        named(fields, p->link_source, "Source _Record");
        named(fields, p->link_target, "_Target Record");
        named(fields, p->link_type, "New Lin_k Type");
        button(fields, "Add _Link", G_CALLBACK(graph_add), p);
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
    p->graph_zoom = 1;
    p->graph_box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_stack_add_titled(GTK_STACK(p->views), p->graph_box, "graph", "Graph");
    GtkWidget *split = adw_overlay_split_view_new();
    adw_overlay_split_view_set_sidebar_position(ADW_OVERLAY_SPLIT_VIEW(split), GTK_PACK_END);
    adw_overlay_split_view_set_show_sidebar(ADW_OVERLAY_SPLIT_VIEW(split), TRUE);
    adw_overlay_split_view_set_min_sidebar_width(ADW_OVERLAY_SPLIT_VIEW(split), 220);
    gtk_widget_set_vexpand(split, TRUE);
    gtk_box_append(GTK_BOX(p->graph_box), split);
    GtkWidget *canvas = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8), *side = gtk_box_new(GTK_ORIENTATION_VERTICAL, 10);
    gtk_widget_set_margin_end(canvas, 10);
    gtk_widget_set_margin_start(side, 10);
    adw_overlay_split_view_set_content(ADW_OVERLAY_SPLIT_VIEW(split), canvas);
    adw_overlay_split_view_set_sidebar(ADW_OVERLAY_SPLIT_VIEW(split), scroller(side, GTK_POLICY_NEVER));
    GtkWidget *filter = gtk_expander_new("Graph Filters");
    gtk_box_append(GTK_BOX(side), filter);
    GtkWidget *options = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_expander_set_child(GTK_EXPANDER(filter), options);
    p->graph_type = gtk_drop_down_new_from_strings(filters);
    named(options, p->graph_type, "Graph _Link Type");
    p->graph_scope = gtk_drop_down_new_from_strings(scopes);
    named(options, p->graph_scope, "Graph _Scope");
    p->graph_tag = entry(options, "Graph _Tag");
    GtkWidget *bar = adw_header_bar_new();
    adw_header_bar_set_show_start_title_buttons(ADW_HEADER_BAR(bar), FALSE);
    adw_header_bar_set_show_end_title_buttons(ADW_HEADER_BAR(bar), FALSE);
    adw_header_bar_set_title_widget(ADW_HEADER_BAR(bar), adw_window_title_new("Memory Graph", NULL));
    GtkWidget *load = gtk_button_new_with_mnemonic("Show _Graph");
    gtk_widget_set_tooltip_text(load, "Load the graph using the current filters");
    g_signal_connect(load, "clicked", G_CALLBACK(graph_show), p);
    adw_header_bar_pack_start(ADW_HEADER_BAR(bar), load);
    GtkWidget *tools = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 0);
    gtk_widget_add_css_class(tools, "linked");
    adw_header_bar_pack_end(ADW_HEADER_BAR(bar), tools);
    gtk_box_append(GTK_BOX(canvas), bar);
    GtkWidget *out = button(tools, "Zoom _Out", G_CALLBACK(graph_zoom), p);
    g_object_set_data(G_OBJECT(out), "zoom-step", GINT_TO_POINTER(-1));
    button(tools, "_Reset Zoom", G_CALLBACK(graph_zoom), p);
    GtkWidget *in = button(tools, "Zoom _In", G_CALLBACK(graph_zoom), p);
    g_object_set_data(G_OBJECT(in), "zoom-step", GINT_TO_POINTER(1));
    p->graph_empty = placeholder("Memory Graph", "view-grid-symbolic", "Choose filters, then select Show Graph.");
    gtk_box_append(GTK_BOX(canvas), p->graph_empty);
    p->graph_canvas = gtk_drawing_area_new();
    gtk_widget_set_hexpand(p->graph_canvas, TRUE);
    gtk_widget_set_vexpand(p->graph_canvas, TRUE);
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->graph_canvas), GTK_ACCESSIBLE_PROPERTY_LABEL, "Memory graph diagram; use the node and relation controls alongside it", -1);
    gtk_drawing_area_set_draw_func(GTK_DRAWING_AREA(p->graph_canvas), graph_draw, p, NULL);
    GtkGesture *click = gtk_gesture_click_new();
    g_signal_connect(click, "pressed", G_CALLBACK(graph_diagram_clicked), p);
    gtk_widget_add_controller(p->graph_canvas, GTK_EVENT_CONTROLLER(click));
    GtkGesture *pan = gtk_gesture_drag_new();
    gtk_gesture_single_set_button(GTK_GESTURE_SINGLE(pan), GDK_BUTTON_MIDDLE);
    g_signal_connect(pan, "drag-begin", G_CALLBACK(graph_pan_begin), p);
    g_signal_connect(pan, "drag-update", G_CALLBACK(graph_pan_update), p);
    gtk_widget_add_controller(p->graph_canvas, GTK_EVENT_CONTROLLER(pan));
    p->graph_scroll = scroller(p->graph_canvas, GTK_POLICY_AUTOMATIC);
    gtk_box_append(GTK_BOX(canvas), p->graph_scroll);
    gtk_widget_set_visible(p->graph_scroll, FALSE);
    GtkWidget *legend = gtk_expander_new("Link Type Legend");
    gtk_box_append(GTK_BOX(canvas), legend);
    p->graph_legend = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
    gtk_expander_set_child(GTK_EXPANDER(legend), p->graph_legend);
    p->graph_node_detail = box(side);
    p->graph_evidence = box(side);
    p->graph_rows = box(side);
}
