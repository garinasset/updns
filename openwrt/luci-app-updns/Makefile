include $(TOPDIR)/rules.mk

PKG_NAME:=luci-app-updns
PKG_VERSION:=1.26.12
PKG_RELEASE:=5
PKG_LICENSE:=MPL-2.0
PKG_LICENSE_FILES:=root/usr/share/licenses/luci-app-updns/LICENSE
PKG_PO_VERSION:=$(PKG_VERSION)-r$(PKG_RELEASE)

LUCI_TITLE:=LuCI support for updns
LUCI_DEPENDS:=+luci-base +updns
LUCI_URL:=https://github.com/garinasset/updns
LUCI_PKGARCH:=all

include ../../luci.mk

# call BuildPackage - OpenWrt buildroot signature
