package main

/*
#cgo LDFLAGS: -L${SRCDIR}/mbelib-neo -lmbe-neo
#cgo CFLAGS: -I${SRCDIR}/mbelib-neo
#include <mbelib.h>
#include <stdlib.h>
#include <string.h>

// Helper to process DMR AMBE frame properly
void decode_dmr_ambe(char ambe_fr[4][24], short* audio_out, int* errs, int* errs2,
                     mbe_parms* cur_mp, mbe_parms* prev_mp, mbe_parms* prev_mp_enhanced) {
    char ambe_d[49];
    char err_str[64];
    memset(ambe_d, 0, sizeof(ambe_d));
    memset(err_str, 0, sizeof(err_str));

    // DMR uses AMBE+2 (3600x2450)
    *errs = mbe_eccAmbe3600x2450C0(ambe_fr);
    mbe_demodulateAmbe3600x2450Data(ambe_fr);
    *errs2 = *errs + mbe_eccAmbe3600x2450Data(ambe_fr, ambe_d);

    // Decode to audio
    mbe_processAmbe2450Data(audio_out, errs, errs2, err_str, ambe_d,
                            cur_mp, prev_mp, prev_mp_enhanced, 3);
}
*/
import "C"

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
	"unsafe"

	"github.com/bwmarrin/discordgo"
	"layeh.com/gopus"
)

type Config struct {
	ServerAddress   string `json:"server_address"`
	ServerPort      int    `json:"server_port"`
	Password        string `json:"password"`
	ClientID        uint32 `json:"client_id"`
	DiscordToken    string `json:"discord_token"`
	DiscordGuildID  string `json:"discord_guild_id"`
	DiscordChannelID string `json:"discord_channel_id"`
}

var config Config

func loadConfig() error {
	// Default values
	config = Config{
		ServerAddress: "localhost",
		ServerPort:    62031,
		Password:      "passw0rd",
		ClientID:      1234567890,
	}

	data, err := os.ReadFile("config.json")
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("config.json required with Discord credentials")
		}
		return err
	}

	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("failed to parse config.json: %v", err)
	}

	if config.DiscordToken == "" {
		return fmt.Errorf("discord_token required in config.json")
	}
	if config.DiscordGuildID == "" {
		return fmt.Errorf("discord_guild_id required in config.json")
	}
	if config.DiscordChannelID == "" {
		return fmt.Errorf("discord_channel_id required in config.json")
	}

	return nil
}

type Client struct {
	conn          *net.UDPConn
	serverAddr    *net.UDPAddr
	authenticated bool

	// MBE decoder state
	curMp          *C.mbe_parms
	prevMp         *C.mbe_parms
	prevMpEnhanced *C.mbe_parms

	// Discord
	discord     *discordgo.Session
	voiceConn   *discordgo.VoiceConnection
	opusEncoder *gopus.Encoder

	// Audio channel for sending to Discord
	audioChan   chan []int16
	stopChan    chan struct{}
}

func main() {
	log.Println("Starting DiscordDMRLink")

	if err := loadConfig(); err != nil {
		log.Fatal("Failed to load config:", err)
	}

	serverAddr := fmt.Sprintf("%s:%d", config.ServerAddress, config.ServerPort)
	log.Printf("DMR Server: %s, Client ID: %d", serverAddr, config.ClientID)

	client := &Client{
		audioChan: make(chan []int16, 100),
		stopChan:  make(chan struct{}),
	}

	// Initialize Discord
	if err := client.initDiscord(); err != nil {
		log.Fatal("Failed to init Discord:", err)
	}
	defer client.cleanupDiscord()

	// Resolve server address
	addr, err := net.ResolveUDPAddr("udp", serverAddr)
	if err != nil {
		log.Fatal("Failed to resolve server address:", err)
	}
	client.serverAddr = addr

	// Create UDP connection
	conn, err := net.ListenUDP("udp", nil)
	if err != nil {
		log.Fatal("Failed to create UDP socket:", err)
	}
	client.conn = conn
	defer conn.Close()

	log.Printf("Connected to DMR server %s", serverAddr)

	// Initialize MBE decoder
	client.initMBE()
	defer client.cleanupMBE()

	// Authenticate with server
	if err := client.authenticate(); err != nil {
		log.Fatal("Authentication failed:", err)
	}

	log.Println("Authenticated successfully")

	// Start keepalive (ping) goroutine
	go client.sendKeepalive()

	// Handle graceful shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	// Start PCM sender goroutine (mirrors dgvoice SendPCM)
	pcmChan := make(chan []int16, 2)
	client.audioChan = pcmChan
	go client.sendPCMToDiscord(pcmChan)

	go client.receiveFrames()

	<-stop
	close(client.stopChan)
	log.Println("Shutting down...")
}

func (c *Client) initMBE() {
	// Allocate MBE parameter structures
	c.curMp = (*C.mbe_parms)(C.malloc(C.sizeof_struct_mbe_parameters))
	c.prevMp = (*C.mbe_parms)(C.malloc(C.sizeof_struct_mbe_parameters))
	c.prevMpEnhanced = (*C.mbe_parms)(C.malloc(C.sizeof_struct_mbe_parameters))
	
	// Initialize to zero
	C.memset(unsafe.Pointer(c.curMp), 0, C.sizeof_struct_mbe_parameters)
	C.memset(unsafe.Pointer(c.prevMp), 0, C.sizeof_struct_mbe_parameters)
	C.memset(unsafe.Pointer(c.prevMpEnhanced), 0, C.sizeof_struct_mbe_parameters)
	
	log.Println("MBE decoder initialized")
}

func (c *Client) cleanupMBE() {
	if c.curMp != nil {
		C.free(unsafe.Pointer(c.curMp))
	}
	if c.prevMp != nil {
		C.free(unsafe.Pointer(c.prevMp))
	}
	if c.prevMpEnhanced != nil {
		C.free(unsafe.Pointer(c.prevMpEnhanced))
	}
	log.Println("MBE decoder cleaned up")
}

func (c *Client) initDiscord() error {
	dg, err := discordgo.New("Bot " + config.DiscordToken)
	if err != nil {
		return fmt.Errorf("failed to create Discord session: %v", err)
	}

	// Enable debug logging
	// dg.LogLevel = discordgo.LogDebug
	
	dg.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildVoiceStates

	if err := dg.Open(); err != nil {
		return fmt.Errorf("failed to open Discord connection: %v", err)
	}

	c.discord = dg
	log.Println("Discord session opened")

	// Join voice channel (main discordgo API - no context parameter)
	log.Printf("Attempting to join voice channel: Guild=%s, Channel=%s", config.DiscordGuildID, config.DiscordChannelID)
	vc, err := dg.ChannelVoiceJoin(config.DiscordGuildID, config.DiscordChannelID, false, false)
	if err != nil {
		return fmt.Errorf("failed to join voice channel: %v", err)
	}
	
	// Enable debug logging on voice connection
	// vc.LogLevel = discordgo.LogDebug

	c.voiceConn = vc
	log.Printf("Joined voice channel %s, waiting for ready...", config.DiscordChannelID)

	// Wait for voice connection to be ready (use Ready field, not Status)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	
	for {
		if vc.Ready {
			log.Println("Voice connection ready!")
			break
		}
		
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for voice connection ready")
		case <-time.After(100 * time.Millisecond):
		}
	}

	// Don't set speaking until we have audio - Discord may disconnect idle speakers

	// Create Opus encoder (48kHz mono)
	// Create Opus encoder (48kHz stereo - Discord expects stereo)
	encoder, err := gopus.NewEncoder(48000, 2, gopus.Audio)
	if err != nil {
		return fmt.Errorf("failed to create Opus encoder: %v", err)
	}
	c.opusEncoder = encoder

	log.Println("Voice connection established successfully")

	return nil
}

func (c *Client) cleanupDiscord() {
	if c.voiceConn != nil {
		c.voiceConn.Disconnect()
	}
	if c.discord != nil {
		c.discord.Close()
	}
	log.Println("Discord disconnected")
}

// sendPCMToDiscord mirrors dgvoice.SendPCM exactly - reads stereo PCM frames
// from channel and sends encoded opus to Discord. No timing needed - discordgo
// handles pacing internally via the OpusSend channel.
func (c *Client) sendPCMToDiscord(pcm <-chan []int16) {
	encoder, err := gopus.NewEncoder(48000, 2, gopus.Audio)
	if err != nil {
		log.Printf("SendPCM: NewEncoder error: %v", err)
		return
	}

	frameCount := 0
	for {
		recv, ok := <-pcm
		if !ok {
			log.Println("SendPCM: PCM channel closed")
			return
		}

		opus, err := encoder.Encode(recv, 960, 960*2*2)
		if err != nil {
			log.Printf("SendPCM: Encoding error: %v", err)
			return
		}

		if c.voiceConn.Ready == false || c.voiceConn.OpusSend == nil {
			log.Println("SendPCM: voice not ready, dropping frame")
			continue
		}

		c.voiceConn.OpusSend <- opus
		frameCount++
		if frameCount%50 == 0 || frameCount < 5 {
			log.Printf("SendPCM: sent frame %d (%d bytes)", frameCount, len(opus))
		}
	}
}

// resample8to48 upsamples audio from 8kHz to 48kHz using linear interpolation
func resample8to48(samples []int16) []int16 {
	if len(samples) == 0 {
		return nil
	}
	// 48000/8000 = 6x upsampling
	output := make([]int16, len(samples)*6)
	for i := 0; i < len(samples)-1; i++ {
		s1 := samples[i]
		s2 := samples[i+1]
		for j := 0; j < 6; j++ {
			// Linear interpolation
			t := float64(j) / 6.0
			output[i*6+j] = int16(float64(s1)*(1-t) + float64(s2)*t)
		}
	}
	// Handle last sample
	for j := 0; j < 6; j++ {
		output[(len(samples)-1)*6+j] = samples[len(samples)-1]
	}
	return output
}

// sendToDiscord resamples 8kHz mono AMBE audio to 48kHz stereo and sends it
func (c *Client) sendToDiscord(samples []int16) {
	resampled := resample8to48(samples)
	// Convert mono to interleaved stereo (960 mono -> 1920 stereo per frame)
	for len(resampled) >= 960 {
		mono := resampled[:960]
		resampled = resampled[960:]
		stereo := make([]int16, 1920)
		for i := 0; i < 960; i++ {
			stereo[i*2] = mono[i]
			stereo[i*2+1] = mono[i]
		}
		select {
		case c.audioChan <- stereo:
		default:
			// channel full, drop
		}
	}
}

// sendTestTone sends a 3 second 440Hz test tone to verify Discord audio works
func (c *Client) sendTestTone() {
	vc := c.voiceConn
	if vc == nil || !vc.Ready || vc.OpusSend == nil {
		log.Println("Test tone: voice connection not ready!")
		return
	}

	log.Println("Sending 3 second 440Hz test tone...")

	// Set speaking BEFORE sending any audio (matches dgvoice pattern)
	if err := vc.Speaking(true); err != nil {
		log.Printf("Test tone: failed to set speaking: %v", err)
	}

	// Generate and send 150 frames (3 seconds) of 440Hz tone
	// Each frame = 1920 int16 samples (960 per channel, stereo interleaved)
	frequency := 440.0
	for frame := 0; frame < 150; frame++ {
		pcm := make([]int16, 960*2)
		for i := 0; i < 960; i++ {
			sampleNum := frame*960 + i
			t := float64(sampleNum) / 48000.0
			sample := int16(math.Sin(2.0*math.Pi*frequency*t) * 16000)
			pcm[i*2] = sample
			pcm[i*2+1] = sample
		}
		// Send via the PCM channel - sendPCMToDiscord handles encoding
		c.audioChan <- pcm
	}

	log.Println("Test tone: all frames queued")

	// Stop speaking after tone completes (give time for frames to drain)
	time.Sleep(4 * time.Second)
	if err := vc.Speaking(false); err != nil {
		log.Printf("Test tone: failed to stop speaking: %v", err)
	}
	log.Println("Test tone complete")
}

func (c *Client) authenticate() error {
	// Send RPTL (login request)
	rptl := make([]byte, 8)
	copy(rptl, "RPTL")
	binary.LittleEndian.PutUint32(rptl[4:], config.ClientID)

	if _, err := c.conn.WriteToUDP(rptl, c.serverAddr); err != nil {
		return fmt.Errorf("failed to send RPTL: %v", err)
	}

	log.Println("Sent RPTL login request")

	// Wait for RPTACK or MSTACK with salt
	buf := make([]byte, 1024)
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err := c.conn.ReadFromUDP(buf)
	if err != nil {
		return fmt.Errorf("failed to receive response: %v", err)
	}

	if n < 6 {
		return fmt.Errorf("response too short: %d bytes", n)
	}

	header := string(buf[:6])
	if header == "MSTNAK" {
		return fmt.Errorf("server rejected login (MSTNAK)")
	}
	
	if header != "RPTACK" && header != "MSTACK" {
		return fmt.Errorf("unexpected response: %s", header)
	}

	// Log the full response packet for debugging
	log.Printf("Response packet (%d bytes): %02x", n, buf[:n])
	
	// Extract salt - it's right after the 6-byte header
	var salt []byte
	if n >= 10 {
		salt = buf[6:10] // Immediately after header
	} else {
		return fmt.Errorf("response too short for salt: %d bytes", n)
	}
	log.Printf("Received %s with salt: %02x%02x%02x%02x", header, salt[0], salt[1], salt[2], salt[3])

	// Send RPTK (key response with hash)
	hash := sha256.Sum256(append(salt, []byte(config.Password)...))
	rptk := make([]byte, 40)
	copy(rptk, "RPTK")
	binary.LittleEndian.PutUint32(rptk[4:], config.ClientID)
	copy(rptk[8:], hash[:])
	
	log.Printf("Hash: %x", hash[:8]) // Log first 8 bytes of hash for debugging
	
	if _, err := c.conn.WriteToUDP(rptk, c.serverAddr); err != nil {
		return fmt.Errorf("failed to send RPTK: %v", err)
	}
	
	log.Println("Sent RPTK authentication")
	
	// Wait for final RPTACK or MSTACK
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err = c.conn.ReadFromUDP(buf)
	if err != nil {
		return fmt.Errorf("failed to receive final response: %v", err)
	}
	
	if n < 6 {
		return fmt.Errorf("final response too short")
	}
	
	header = string(buf[:6])
	if header == "MSTNAK" {
		return fmt.Errorf("authentication rejected (MSTNAK)")
	}
	
	if header != "RPTACK" && header != "MSTACK" {
		return fmt.Errorf("unexpected final response: %s", header)
	}
	
	log.Printf("Authentication successful! (%s)", header)
	
	c.authenticated = true
	c.conn.SetReadDeadline(time.Time{}) // Clear deadline
	
	return nil
}

func (c *Client) sendKeepalive() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	
	for range ticker.C {
		// Send MSTPING packet with our client ID
		ping := make([]byte, 11)
		copy(ping, "MSTPING")
		binary.LittleEndian.PutUint32(ping[7:], config.ClientID)
		c.conn.WriteToUDP(ping, c.serverAddr)
		log.Println("Sent MSTPING keepalive")
	}
}



func (c *Client) receiveFrames() {
	buf := make([]byte, 2048)
	
	for {
		n, _, err := c.conn.ReadFromUDP(buf)
		if err != nil {
			log.Printf("Error reading from UDP: %v", err)
			continue
		}
		
		if n < 4 {
			continue
		}
		
		header := string(buf[:4])
		
		// Log all packets for debugging
		if header != "DMRD" {
			log.Printf("Received %s packet (%d bytes)", header, n)
		}
		
		// Handle different packet types
		switch header {
		case "DMRD":
			// DMR data frame
			if n >= 53 {
				c.handleDMRFrame(buf[:n])
			}
		case "MSTP":
			// Master ping - respond with RPTPONG
			pong := make([]byte, 11)
			copy(pong, "RPTPONG")
			binary.LittleEndian.PutUint32(pong[7:], config.ClientID)
			c.conn.WriteToUDP(pong, c.serverAddr)
			log.Println("Responded to MSTP with RPTPONG")
		case "MSTC":
			// Master control - log it
			log.Printf("Received MSTC (Master Control): %02x", buf[:n])
		default:
			// Unknown packet
			log.Printf("Unknown packet type: %s (%02x)", header, buf[:min(20, n)])
		}
	}
}

func (c *Client) handleDMRFrame(frame []byte) {
	// Extract basic info
	seq := frame[4]
	srcID := uint32(frame[5])<<16 | uint32(frame[6])<<8 | uint32(frame[7])
	dstID := uint32(frame[8])<<16 | uint32(frame[9])<<8 | uint32(frame[10])
	slotType := frame[15]
	frameType := slotType & 0x3F
	isSlot2 := (slotType & 0x80) != 0
	
	slot := 1
	if isSlot2 {
		slot = 2
	}
	
	// DEBUG: Show raw bytes for destination ID
	if seq == 0 || seq == 1 {
		log.Printf("RAW FRAME: seq=%d bytes[8-10]=%02x %02x %02x => dstID=%d", 
			seq, frame[8], frame[9], frame[10], dstID)
	}
	
	// Log ALL talkgroup activity
	log.Printf("DMR Frame: Seq=%d Slot=%d Type=0x%02x SRC=%d DST=%d (TG)", 
		seq, slot, frameType, srcID, dstID)
	
	// Only process voice frames (not headers/terminators)
	if frameType == 0x21 || frameType == 0x22 {
		// Voice header or terminator
		if frameType == 0x21 {
			log.Printf("Voice START from %d to TG %d", srcID, dstID)
		} else {
			log.Printf("Voice END from %d to TG %d", srcID, dstID)
		}
		return
	}
	
	// Extract voice payload (33 bytes starting at offset 20)
	if len(frame) >= 53 {
		voicePayload := frame[20:53]
		
		// Debug: dump first frame payload
		if seq == 1 {
			log.Printf("Raw payload (first 16 bytes): % x", voicePayload[:16])
		}
		
		// DMR voice burst structure:
		// - 12 dibits: CACH
		// - 36 dibits: AMBE frame 1
		// - 18 dibits: AMBE frame 2 (first half)
		// - 24 dibits: Sync/Embedded signaling
		// - 18 dibits: AMBE frame 2 (second half)
		// - 36 dibits: AMBE frame 3
		// Total: 144 dibits = 288 bits = 36 bytes
		// But payload is only 33 bytes (264 bits), so we need to be careful
		
		c.decodeAMBEFromPayload(voicePayload)
	}
}

// DMR interleave patterns from dsd-neo
var rW = []int{0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1,
	0, 1, 0, 1, 0, 2, 0, 2, 0, 2, 0, 2, 0, 2, 0, 2, 0, 2}
var rX = []int{23, 10, 22, 9, 21, 8, 20, 7, 19, 6, 18, 5, 17, 4, 16, 3, 15, 2,
	14, 1, 13, 0, 12, 10, 11, 9, 10, 8, 9, 7, 8, 6, 7, 5, 6, 4}
var rY = []int{0, 2, 0, 2, 0, 2, 0, 2, 0, 3, 0, 3, 1, 3, 1, 3, 1, 3,
	1, 3, 1, 3, 1, 3, 1, 3, 1, 3, 1, 3, 1, 3, 1, 3, 1, 3}
var rZ = []int{5, 3, 4, 2, 3, 1, 2, 0, 1, 13, 0, 12, 22, 11, 21, 10, 20, 9,
	19, 8, 18, 7, 17, 6, 16, 5, 15, 4, 14, 3, 13, 2, 12, 1, 11, 0}

func (c *Client) decodeAMBEFromPayload(payload []byte) {
	// DMR voice burst structure in Homebrew/MMDVM protocol:
	// The 33-byte payload contains 264 bits organized as:
	// - Bytes 0-12 (13 bytes, 104 bits): Voice data part 1
	// - Bytes 13-17 (5 bytes, 40 bits): Sync/EMB
	// - Bytes 18-32 (15 bytes, 120 bits): Voice data part 2
	//
	// Voice data = 104 + 120 = 224 bits, but we need 216 bits for 3 AMBE frames
	// The extra bits are likely CACH or padding
	
	// Convert payload to dibits
	// Each byte contains 4 dibits (2 bits each), MSB first
	dibits := make([]byte, 132) // 264 bits = 132 dibits
	for i := 0; i < 33 && i*4 < len(dibits); i++ {
		dibits[i*4+0] = (payload[i] >> 6) & 0x03
		dibits[i*4+1] = (payload[i] >> 4) & 0x03
		dibits[i*4+2] = (payload[i] >> 2) & 0x03
		dibits[i*4+3] = payload[i] & 0x03
	}
	
	var ambe_fr1 [4][24]C.char
	var ambe_fr2 [4][24]C.char
	var ambe_fr3 [4][24]C.char
	
	// DMR burst dibit layout:
	// 0-11: CACH (12 dibits)
	// 12-47: AMBE frame 1 (36 dibits)
	// 48-65: AMBE frame 2 first half (18 dibits)
	// 66-89: Sync/EMB (24 dibits)
	// 90-107: AMBE frame 2 second half (18 dibits)
	// 108-143: AMBE frame 3 (36 dibits)
	// Total: 144 dibits, but we only have 132 from 33 bytes
	// This means CACH might not be included, adjusting offsets:
	
	// Without CACH:
	// 0-35: AMBE frame 1 (36 dibits)
	// 36-53: AMBE frame 2 first half (18 dibits)
	// 54-77: Sync/EMB (24 dibits)
	// 78-95: AMBE frame 2 second half (18 dibits)
	// 96-131: AMBE frame 3 (36 dibits)
	
	dibitIdx := 0
	
	// AMBE frame 1 (36 dibits)
	for i := 0; i < 36 && dibitIdx < len(dibits); i++ {
		dibit := dibits[dibitIdx]
		dibitIdx++
		ambe_fr1[rW[i]][rX[i]] = C.char((dibit >> 1) & 1)
		ambe_fr1[rY[i]][rZ[i]] = C.char(dibit & 1)
	}
	
	// AMBE frame 2 first half (18 dibits)
	for i := 0; i < 18 && dibitIdx < len(dibits); i++ {
		dibit := dibits[dibitIdx]
		dibitIdx++
		ambe_fr2[rW[i]][rX[i]] = C.char((dibit >> 1) & 1)
		ambe_fr2[rY[i]][rZ[i]] = C.char(dibit & 1)
	}
	
	// Skip Sync/EMB (24 dibits)
	dibitIdx += 24
	
	// AMBE frame 2 second half (18 dibits)
	for i := 18; i < 36 && dibitIdx < len(dibits); i++ {
		dibit := dibits[dibitIdx]
		dibitIdx++
		ambe_fr2[rW[i]][rX[i]] = C.char((dibit >> 1) & 1)
		ambe_fr2[rY[i]][rZ[i]] = C.char(dibit & 1)
	}
	
	// AMBE frame 3 (36 dibits)
	for i := 0; i < 36 && dibitIdx < len(dibits); i++ {
		dibit := dibits[dibitIdx]
		dibitIdx++
		ambe_fr3[rW[i]][rX[i]] = C.char((dibit >> 1) & 1)
		ambe_fr3[rY[i]][rZ[i]] = C.char(dibit & 1)
	}
	
	// Decode all three AMBE frames using proper DMR AMBE+2 codec
	c.decodeAMBEFrame(&ambe_fr1)
	c.decodeAMBEFrame(&ambe_fr2)
	c.decodeAMBEFrame(&ambe_fr3)
}

func (c *Client) decodeAMBEFrame(ambe_fr *[4][24]C.char) {
	var errs, errs2 C.int
	var audioOut [160]C.short

	// Use the proper DMR AMBE+2 decode pipeline
	C.decode_dmr_ambe(&ambe_fr[0], &audioOut[0], &errs, &errs2,
		c.curMp, c.prevMp, c.prevMpEnhanced)

	// Convert to int16 slice, amplify, and check for non-zero audio
	samples := make([]int16, 160)
	maxSample := int16(0)
	for i := 0; i < 160; i++ {
		// Amplify by 4x (AMBE output is typically quiet)
		amplified := int32(audioOut[i]) * 4
		// Clamp to int16 range
		if amplified > 32767 {
			amplified = 32767
		} else if amplified < -32768 {
			amplified = -32768
		}
		samples[i] = int16(amplified)
		if samples[i] > maxSample {
			maxSample = samples[i]
		}
		if -samples[i] > maxSample {
			maxSample = -samples[i]
		}
	}
	
	// Always log when we decode audio
	if maxSample > 100 {
		log.Printf("AMBE decoded: max=%d errs=%d errs2=%d - sending to Discord", maxSample, errs, errs2)
	}

	// Send to Discord
	c.sendToDiscord(samples)
}
