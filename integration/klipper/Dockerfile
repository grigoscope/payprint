# A simulated Klipper printer for the klipper integration test: Klipper and
# Moonraker as they run on a real printer, with the MCU emulated in simulavr.
# Image: https://github.com/mainsail-crew/virtual-klipper-printer (pinned).
FROM ghcr.io/mainsail-crew/virtual-klipper-printer@sha256:944e79f1bea8abd617ee3524633c74a2e97d2908d585cfca8e7f96dd84bd3811
COPY --chown=1000:1000 printer.cfg moonraker.conf /home/printer/printer_data/config/
RUN mkdir -p /home/printer/printer_data/config/addons
