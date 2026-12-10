#ifndef NINIXW_GUI_CONTEXTMENU_H_
#define NINIXW_GUI_CONTEXTMENU_H_

#include <string>
#include <vector>

#include <FL/Fl.H>
#include <FL/Fl_Window.H>
#include <FL/Fl_Menu_Item.H>
#include <json/json.h>

class ContextMenuWindow : public Fl_Window {
    private:
        bool once_;
        int pos_x_, pos_y_;
        std::vector<uchar> shape_;
        std::unique_ptr<Fl_RGB_Image> img_;
        std::vector<Fl_Menu_Item> &list_;
        Json::Value value_;
    public:
        ContextMenuWindow(std::vector<Fl_Menu_Item> &list);
        ~ContextMenuWindow();

        Fl_Menu_Item *menu() {
            return list_.data();
        }
        int handle(int e) override;
};

#endif // NINIXW_GUI_CONTEXTMENU_H_
